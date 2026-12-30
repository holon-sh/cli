package installation

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/fsnotify/fsnotify"
	"github.com/klauspost/compress/zstd"
	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/recipe"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	devDebounce = 50 * time.Millisecond
	watching    = "Watching for changes."
	sentSuffix  = ".sent"
)

type devChange struct {
	contexts map[string]bool
	manifest bool
}

type fileWatcher interface {
	Add(string) error
	Close() error
	events() (<-chan fsnotify.Event, <-chan error)
}

type fsnotifyWatcher struct{ *fsnotify.Watcher }

func (w fsnotifyWatcher) events() (<-chan fsnotify.Event, <-chan error) { return w.Events, w.Errors }
func watchFiles() (fileWatcher, error) {
	w, err := fsnotify.NewWatcher()
	return fsnotifyWatcher{w}, err
}

type devWatcher struct {
	watcher     fileWatcher
	metadata    map[string]bool
	contexts    map[string]string
	discoverDir string
	discovered  []manifest.App
	discoverErr string
	changes     chan devChange
	output      *progressOutput
	done        chan struct{}
}

func newDevWatcher(manifest manifestSpec, watch func() (fileWatcher, error), output *progressOutput) (_ *devWatcher, err error) {
	watcher, err := watch()
	if err != nil {
		return nil, fmt.Errorf("watch build contexts: %w", err)
	}
	defer func() {
		if err != nil {
			_ = watcher.Close()
			err = fmt.Errorf("watch build contexts: %w", err)
		}
	}()
	metadata := map[string]bool{}
	if manifest.file != "" {
		metadata[manifest.file] = true
	}
	if manifest.startDir != "" {
		dirs := slices.Concat([]string{manifest.baseDir, manifest.startDir}, manifest.watchManifestDirs)
		if checkout := typegen.CheckoutRoot(manifest.startDir); checkout != "" {
			for dir := manifest.startDir; dir != checkout; dir = filepath.Dir(dir) {
				dirs = append(dirs, filepath.Dir(dir))
			}
		}
		for _, dir := range dirs {
			metadata[filepath.Join(dir, "holon.yaml")] = true
			metadata[filepath.Join(dir, "holon.yml")] = true
		}
	}
	w := &devWatcher{
		watcher: watcher, metadata: metadata, contexts: map[string]string{}, discovered: manifest.discovered,
		changes: make(chan devChange), output: output, done: make(chan struct{}),
	}
	if manifest.discovers {
		w.discoverDir = manifest.baseDir
	}
	for _, app := range manifest.Apps {
		if app.Descriptor != "" {
			w.metadata[canonicalFile(app.Descriptor)] = true
		}
		if app.Path == "" {
			continue
		}
		canonPath := canonicalDir(app.Path)
		w.metadata[filepath.Join(canonPath, "server.json")] = true
		w.contexts[app.Path] = canonPath
		rules, rErr := typegen.ReadSourceRules(canonPath)
		if rErr == nil {
			rErr = w.watchTree(rules, canonPath)
		}
		if rErr != nil {
			return nil, rErr
		}
	}
	if w.discoverDir != "" {
		if err = w.watchDiscovery(); err != nil {
			return nil, fmt.Errorf("watch discovery directory: %w", err)
		}
	}
	for p := range w.metadata {
		if err = watcher.Add(filepath.Dir(p)); err != nil {
			return nil, fmt.Errorf("watch descriptor or manifest: %w", err)
		}
	}
	go w.run()
	return w, nil
}

func (w *devWatcher) watchDiscovery() error {
	entries, err := os.ReadDir(w.discoverDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !protocol.ValidAppName(entry.Name()) {
			continue
		}
		for _, dir := range []string{"", "src"} {
			if err := w.watcher.Add(filepath.Join(w.discoverDir, entry.Name(), dir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (w *devWatcher) discover() bool {
	if w.discoverDir == "" {
		return false
	}
	_ = w.watchDiscovery()
	apps, err := manifest.DiscoverApps(w.discoverDir)
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	changed := !slices.Equal(w.discovered, apps) || w.discoverErr != errText
	w.discovered, w.discoverErr = apps, errText
	return changed
}

func (w *devWatcher) watchTree(rules *typegen.SourceRules, dir string) error {
	return filepath.WalkDir(dir, func(p string, item fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, fs.ErrNotExist) || walkErr == nil && !item.IsDir() {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if _, below, err := rules.Ignored(p, true); err != nil {
			return err
		} else if below {
			return filepath.SkipDir
		}
		if err := w.watcher.Add(p); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}

func (w *devWatcher) run() {
	defer close(w.done)
	pending := devChange{contexts: map[string]bool{}}
	var debounce <-chan time.Time
	var output chan<- devChange
	events, errs := w.watcher.events()
	// Editor backups, vim's write test and swap files, Emacs locks/auto-saves, and JetBrains temp copies are ignored.
	editorPatterns := []string{"*~", "4913", ".*.sw?", ".#*", "#*#", "*___jb_*"}
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return
			}
			if !event.Has(fsnotify.Write | fsnotify.Create | fsnotify.Remove | fsnotify.Rename) {
				continue
			}
			p := canonicalFile(filepath.Clean(event.Name))
			if slices.ContainsFunc(editorPatterns, func(pat string) bool { m, _ := filepath.Match(pat, filepath.Base(p)); return m }) {
				continue
			}
			pending.manifest = pending.manifest || w.metadata[p]
			for appPath, canonRoot := range w.contexts {
				if rel, _ := filepath.Rel(canonRoot, p); !filepath.IsLocal(rel) {
					continue
				}
				rules, err := typegen.ReadSourceRules(canonRoot)
				var ignored, below, dir bool
				if err == nil {
					info, statErr := os.Stat(p)
					dir = statErr == nil && info.IsDir()
					ignored, below, err = rules.Ignored(p, dir)
				}
				if err == nil {
					if slices.Contains([]string{".dockerignore", ".gitignore", ".gitmodules", ".git"}, filepath.Base(p)) {
						pending.contexts[appPath] = true
						err = w.watchTree(rules, filepath.Dir(p))
					} else {
						if dir && !below && event.Op.Has(fsnotify.Create) {
							err = w.watchTree(rules, p)
						}
						if !ignored {
							pending.contexts[appPath] = true
						}
					}
				}
				w.output.problem("file watcher", err)
			}
			debounce = time.After(devDebounce)
		case <-debounce:
			pending.manifest = w.discover() || pending.manifest
			if len(pending.contexts) != 0 || pending.manifest {
				output = w.changes
			}
		case output <- pending:
			pending, output = devChange{contexts: map[string]bool{}}, nil
		case err, ok := <-errs:
			if !ok {
				return
			}
			w.output.problem("file watcher", err)
		}
	}
}

func (w *devWatcher) Close() error { err := w.watcher.Close(); <-w.done; return err }

type devLoop struct {
	buildOptions
	originFlag         string
	apps               []string
	watch              func() (fileWatcher, error)
	manifest           manifestSpec
	started            time.Time
	session            protocol.SessionResponse
	attached           bool // the run goes on once the apps are ready, and sends their saves
	unapplied, rollout bool
	sent               map[string]heldSource
	dirty, failed      map[string]bool
	contracts          map[string]heldContract
	unlock             func()
}

type heldContract struct {
	served   *typegen.Served
	document *typegen.Document
	err      error
}

// heldSource is what an app's pod was last sent. It is empty for an app that an earlier run sent, unless resume took up its record.
type heldSource struct {
	page                              bool   // whether the pod was asked for the page
	mount                             string // where the pod was asked to serve it
	files, pageFiles, started, source string
	readySince                        protocol.Time
	verify                            <-chan bool
}

type savedSource struct {
	Page                              bool
	Files, PageFiles, Started, Source string
	ReadySince                        protocol.Time
}

type sessionRead struct {
	session protocol.SessionResponse
	err     error
}

func (d *devLoop) markBuilding(apps []protocol.App) {
	d.rollout = true
	for _, app := range apps {
		d.output.building(app.Name, "building")
	}
}

func (d *devLoop) run(ctx context.Context, stdout io.Writer) error {
	watcher, err := newDevWatcher(d.manifest, d.watch, d.output)
	if err != nil {
		return err
	}
	defer func() { _ = watcher.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	var background sync.WaitGroup
	session := d.session.Name
	background.Go(func() {
		ticker := time.NewTicker(renewalInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = d.manager.Call(ctx, protocol.DevHost, protocol.ToolRenewSession, protocol.SessionRequest{Session: session}, nil)
			}
		}
	})
	if d.output.verbose {
		background.Go(func() {
			input := protocol.SessionLogsRequest{Session: session, Since: d.started.Format(time.RFC3339Nano)}
			if err := d.manager.StreamLogs(ctx, input, stdout); ctx.Err() == nil {
				d.output.problem("log stream", fmt.Errorf("stopped: %w", err))
			}
		})
	}
	defer func() { cancel(); background.Wait() }()
	for ctx.Err() == nil {
		if d.rollout {
			ready, err := SessionReady(d.session)
			if err != nil {
				return err
			}
			if ready {
				_ = d.start(ctx)
				d.recordSent()
				d.output.finishApps(true)
				if len(d.failed) == 0 {
					if err := d.output.endpoints(stdout, "Ready", d.manager, d.session.Name, d.manifest.Apps); err != nil {
						return err
					}
				}
			}
		}
		reportSessionProgress(d.session, d.output, d.rollout)
		changes := watcher.changes
		if lifecyclePending(d.session) {
			changes = nil
		}
		read, stopRead := d.readSession(ctx)
		select {
		case <-ctx.Done():
			stopRead()
			return nil
		case result := <-read:
			stopRead()
			if err := d.poll(result.session, result.err); err != nil {
				return err
			}
		case change := <-changes:
			stopRead()
			if d.rebuild(ctx, change) {
				next, err := newDevWatcher(d.manifest, d.watch, d.output)
				if err != nil {
					return err
				}
				_ = watcher.Close()
				watcher = next
			}
		}
	}
	return nil
}

func (d *devLoop) readSession(ctx context.Context) (<-chan sessionRead, func()) {
	ctx, stop := context.WithCancel(ctx)
	name, revision, result := d.session.Name, d.session.Revision, make(chan sessionRead, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		session, err := d.manager.awaitSession(ctx, name, revision)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(workflowPoll):
			}
		}
		d.output.notices(session.Compute)
		result <- sessionRead{session.SessionResponse, err}
	})
	return result, func() { stop(); wg.Wait() }
}

func (d *devLoop) poll(current protocol.SessionResponse, err error) error {
	if expiry, err := time.Parse(time.RFC3339Nano, d.session.ExpiresAt); err == nil && !expiry.After(time.Now()) {
		return errors.New("development session lease expired")
	}
	if slices.Contains([]int{http.StatusNotFound, http.StatusGone}, HTTPStatus(err)) {
		return errors.New("development session is no longer available")
	}
	if signedOut(err) || errors.Is(err, errCredentialChanged) {
		return err
	}
	if err != nil {
		return nil
	}
	d.rollout = d.rollout || terminalCondition(d.session.Condition(protocol.ConditionReady))
	d.session = current
	condition := current.Condition(protocol.ConditionReady)
	if slices.Contains([]string{protocol.ReasonLeaseExpired, protocol.ReasonDeleting}, condition.Reason) {
		return errors.New("development session is no longer active")
	}
	if condition.Status == protocol.ConditionTrue {
		d.output.problem("remote deployment", nil)
	}
	if !terminalCondition(condition) {
		return nil
	}
	message := "remote session unavailable"
	if current.Condition(protocol.ConditionAvailable).Status == protocol.ConditionTrue {
		message = "remote update failed; existing service remains available"
	}
	d.output.problem("remote deployment",
		fmt.Errorf("%s (generation %d): %s: %s", message, current.Generation, condition.Reason, condition.Message))
	d.settle()
	d.output.finishApps(false)
	return nil
}

func (d *devLoop) rebuild(ctx context.Context, change devChange) bool {
	rewatch := false
	if change.manifest || d.unapplied {
		redeployed, watchChanged, err := d.apply(ctx)
		if ctx.Err() != nil {
			return false
		}
		d.unapplied = err != nil
		d.output.problem("manifest", err)
		if redeployed {
			return true
		}
		rewatch = watchChanged
	}
	for _, app := range d.manifest.Apps {
		d.dirty[app.Name] = d.dirty[app.Name] || change.contexts[app.Path]
	}
	_ = d.sync(ctx)
	d.recordSent()
	if !d.rollout {
		d.output.finishApps(true)
	}
	return rewatch
}

func (d *devLoop) recordSession() {
	record := d.manager.sessionRecordPath(d.manifest, d.apps)
	_ = writePrivateFile(record, true, []byte(d.session.Name))
}

func (d *devLoop) recordSent() {
	saved := map[string]savedSource{}
	for name, s := range d.sent {
		if s.readySince != (protocol.Time{}) && s.mount == "" {
			saved[name] = savedSource{s.page, s.files, s.pageFiles, s.started, s.source, s.readySince}
		}
	}
	data, _ := json.Marshal(saved)
	_ = writePrivateFile(d.manager.sessionRecordPath(d.manifest, d.apps)+sentSuffix, true, data)
}

func (d *devLoop) checkOrigin(manifest manifestSpec) error {
	origin, err := resolveOrigin(ClientConfig{Origin: d.originFlag, noManifest: manifest.file == ""}, d.manager.configDir(), &manifest.Origin)
	if err != nil {
		return err
	}
	if origin != d.manager.baseURL {
		return fmt.Errorf("installation changed from %s to %s; restart holon dev", d.manager.baseURL, origin)
	}
	return nil
}

func (d *devLoop) apply(ctx context.Context) (bool, bool, error) {
	file := ""
	if d.manifest.startDir == "" {
		file = d.manifest.file
	}
	manifest, err := resolveManifestFile(file, d.manifest.startDir)
	if err != nil {
		return false, false, err
	}
	if err := d.checkOrigin(manifest); err != nil {
		return false, false, err
	}
	manifest.sources = d.manifest.sources
	manifest.watchManifestDirs = d.manifest.watchManifestDirs
	if !slices.Contains(manifest.watchManifestDirs, d.manifest.baseDir) {
		manifest.watchManifestDirs = append(slices.Clone(manifest.watchManifestDirs), d.manifest.baseDir)
	}
	apps := d.apps
	if d.manifest.implicitApps {
		apps, err = manifest.selectApps(nil)
	} else {
		err = manifest.discover(apps)
	}
	if err != nil {
		return false, false, err
	}
	resolved, err := resolveManifest(ctx, d.buildOptions, manifest, d.session.Apps, apps...)
	if err != nil {
		return false, false, err
	}
	if reflect.DeepEqual(resolved.Apps, d.manifest.Apps) {
		rewatch := resolved.file != d.manifest.file || resolved.baseDir != d.manifest.baseDir || resolved.discovers != d.manifest.discovers
		if rewatch || resolved.defaultApp != d.manifest.defaultApp || resolved.Origin != d.manifest.Origin || !slices.Equal(apps, d.apps) {
			d.manifest = resolved
			d.apps = apps
			d.recordSession()
		}
		return false, rewatch, nil
	}
	d.output.status("", deployingApps, ansi.ProgramStateWorking)
	d.unlock()
	if d.unlock, err = lockSources(resolved); err != nil {
		d.unlock = func() {}
		return false, false, err
	}
	request, err := uploadManifest(ctx, resolved, d.session.Apps, d.buildOptions)
	if err == nil {
		err = d.update(ctx, request)
	}
	if err != nil {
		return false, false, err
	}
	d.manifest = resolved
	d.apps = apps
	maps.DeleteFunc(d.sent, func(name string, _ heldSource) bool { return d.local(name) == nil })
	d.recordSession()
	return true, true, nil
}

func (d *devLoop) update(ctx context.Context, desired protocol.AppsRequest) error {
	var remove []string
	for _, app := range d.session.Apps {
		if !app.Inherited && !slices.ContainsFunc(desired.Apps, func(k protocol.App) bool { return k.Name == app.Name }) {
			remove = append(remove, app.Name)
		}
	}
	updated, err := replaceExecution(ctx, d.manager, d.session.Name, d.session, desired, remove...)
	if err != nil {
		return err
	}
	d.markBuilding(desired.Apps)
	for _, name := range remove {
		d.output.status(name, "removed", ansi.ProgramStateDone)
	}
	d.session = updated
	return nil
}

func (m *Client) appContract(ctx context.Context, session, app string) (*typegen.Served, error) {
	answer := &typegen.Served{}
	return answer, m.Call(ctx, ControlPlane(session), protocol.ToolGetAppContract,
		protocol.AppRequest{Session: session, App: app}, answer)
}

func (m *Client) appDocument(ctx context.Context, session, app string) (*typegen.Document, error) {
	answer, err := m.appContract(ctx, session, app)
	if err != nil {
		return nil, err
	}
	return answer.Document(app)
}

func (d *devLoop) settle() {
	d.rollout = false
	clear(d.dirty)
	clear(d.failed)
	for _, app := range d.manifest.Apps {
		d.dirty[app.Name] = true
	}
}

func (d *devLoop) start(ctx context.Context) error {
	d.settle()
	maps.DeleteFunc(d.contracts, func(name string, _ heldContract) bool { return d.local(name) == nil })
	for _, app := range d.manifest.Apps {
		d.readOutside(ctx, app)
		if app.resolved.Binding {
			d.contracts[app.Name] = heldContract{document: cmp.Or(app.resolved.document, &typegen.Document{Metadata: &typegen.Metadata{}})}
		}
		if _, sent := d.sent[app.Name]; sent && d.read(ctx, app.Name) != nil {
			delete(d.sent, app.Name)
		}
	}
	return d.sync(ctx)
}

func (d *devLoop) sync(ctx context.Context) error {
	turns := map[string]int{}
	pending := func(name string) bool { return d.dirty[name] && turns[name] < 3 }
	next := func(app manifestApp) bool {
		return pending(app.Name) && !slices.ContainsFunc(app.uses(), pending)
	}
	for i := slices.IndexFunc(d.manifest.Apps, next); i >= 0; i = slices.IndexFunc(d.manifest.Apps, next) {
		app := d.manifest.Apps[i]
		turns[app.Name]++
		delete(d.dirty, app.Name)
		delete(d.failed, app.Name)
		restarted, err := d.build(ctx, app)
		if err == nil {
			for _, user := range d.manifest.Apps {
				if restarted && d.failed[user.Name] && slices.Contains(user.uses(), app.Name) {
					d.dirty[user.Name] = true
				}
			}
			continue
		}
		if pending(app.Name) {
			continue
		}
		d.failed[app.Name] = true
		reason, output := err.Error(), ""
		if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
			reason, output = failure.Message, failure.Output
		}
		d.output.failed(app.Name, reason, output)
	}
	clear(d.dirty)
	var unread []error
	published := map[string]*typegen.Metadata{}
	for _, name := range slices.Sorted(maps.Keys(d.contracts)) {
		if contract := d.contracts[name]; contract.err == nil {
			published[name] = contract.document.Metadata
		} else if d.local(name) == nil {
			unread = append(unread, fmt.Errorf("%s: %w", name, contract.err))
		}
	}
	d.output.problem("MCP contracts", errors.Join(unread...))
	err := checkExpectations(d.manifest.Apps, published)
	d.output.problem("MCP types", err)
	if len(d.failed) != 0 {
		return errors.New("an app did not start from its source")
	}
	return err
}

func (d *devLoop) local(name string) *manifestApp {
	i := slices.IndexFunc(d.manifest.Apps, func(app manifestApp) bool { return app.Name == name && app.Path != "" })
	if i < 0 {
		return nil
	}
	return &d.manifest.Apps[i]
}

func (app manifestApp) uses() []string {
	return slices.Concat(app.resolved.Requires, app.resolved.Bindings)
}

func (d *devLoop) build(ctx context.Context, app manifestApp) (restarted bool, err error) {
	if app.Path == "" {
		return false, nil
	}
	for _, name := range app.resolved.Requires {
		if d.local(name) != nil && d.contracts[name].served == nil {
			return false, fmt.Errorf("not updated, because %s failed", name)
		}
	}
	if !slices.ContainsFunc(d.session.Apps, func(c protocol.App) bool { return c.Name == app.Name }) {
		return false, errors.New("application removed from the session")
	}
	for _, name := range app.packages() {
		if _, read := d.contracts[name]; !read {
			document, err := d.manager.installedDocument(ctx, d.session.Apps, name, d.HTTPClient)
			if err != nil {
				return false, fmt.Errorf("%s: %w", name, err)
			}
			d.contracts[name] = heldContract{document: document}
		}
	}
	own := d.contracts[app.Name].served
	restarted, err = d.reloadApp(ctx, app, own)
	if restarted {
		d.readOutside(ctx, app)
	}
	if _, runs := d.sent[app.Name]; restarted && runs && !app.resolved.Binding {
		if unread := d.read(ctx, app.Name); unread != nil {
			delete(d.sent, app.Name)
			err = cmp.Or(err, unread)
		}
	}
	return restarted, err
}

func (d *devLoop) readOutside(ctx context.Context, app manifestApp) {
	for _, name := range app.requires() {
		if d.local(name) == nil {
			_ = d.read(ctx, name)
		}
	}
}

func (d *devLoop) read(ctx context.Context, name string) error {
	last, next := d.contracts[name], heldContract{}
	if next.served, next.err = d.manager.appContract(ctx, d.session.Name, name); next.err == nil {
		next.document, next.err = next.served.Document(name)
	}
	if app := d.local(name); app != nil && next.err == nil {
		next.err = d.check(ctx, *app, next.served)
	}
	if next.err != nil {
		last.err = next.err
		d.contracts[name] = last
		return next.err
	}
	d.contracts[name] = next
	for _, app := range d.manifest.Apps {
		if app.Name == name || slices.Contains(app.resolved.Requires, name) {
			d.dirty[app.Name] = d.dirty[app.Name] || !reflect.DeepEqual(next.served, last.served)
		}
	}
	return nil
}

func (d *devLoop) check(ctx context.Context, app manifestApp, served *typegen.Served) error {
	findings, err := served.Check(app.resolved.descriptor, app.resolved.Access.Tools)
	if err == nil {
		d.output.findings(app.Name, findings)
		_, err = d.clients(ctx, app, served)
	}
	return err
}

func (d *devLoop) clients(ctx context.Context, app manifestApp, own *typegen.Served) (*typegen.Prepared, error) {
	consumer, err := pathAppConsumer(app)
	if err != nil || consumer == nil {
		return nil, err
	}
	if consumer.Server.Served = own; own == nil {
		consumer.Server, consumer.ServerUnread = typegen.Path{}, consumer.Server.Dir != ""
	}
	for _, name := range slices.Concat(app.resolved.Requires, app.packages()) {
		if document := d.contracts[name].document; document != nil {
			consumer.Sources = append(consumer.Sources, typegen.Source{Alias: name, Server: document})
		}
	}
	consumers, options := []typegen.Consumer{*consumer}, typegen.Options{HTTPClient: d.HTTPClient, Stderr: d.output.logs()}
	if err := typegen.MapClients(consumers, options); err != nil {
		return nil, err
	}
	return typegen.Prepare(ctx, consumers, options)
}

func (d *devLoop) reloadApp(ctx context.Context, app manifestApp, own *typegen.Served) (restarted bool, err error) {
	defer d.output.measure(app.Name, "reload")()
	prepared, err := d.clients(ctx, app, own)
	if err != nil {
		return false, err
	}
	if prepared != nil && own == d.contracts[app.Name].served {
		if err := prepared.Write(io.Discard); err != nil {
			return false, err
		}
		if err := prepared.GetModules(ctx, app.Name); err != nil {
			return false, err
		}
	}
	userDir, err := os.MkdirTemp("", "holon-source-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(userDir) }()
	fp, err := snapshotSource(app, userDir)
	if err != nil {
		return false, err
	}
	var genDir string
	if prepared != nil {
		genDir, err = os.MkdirTemp("", "holon-generated-")
		if err != nil {
			return false, err
		}
		defer func() { _ = os.RemoveAll(genDir) }()
		if err := prepared.WriteClients(app.Name, genDir); err != nil {
			return false, err
		}
		fp += fmt.Sprint(prepared.Metadata()[app.Name].Requires)
	}
	if err := checkSourceEntry(app, userDir); err != nil {
		return false, err
	}
	steps, err := recipe.Read(os.DirFS(userDir), recipe.Development)
	if err != nil {
		return false, fmt.Errorf("%s: %w", app.Name, err)
	}
	// The pod restarts the app for a page it is asked to build, so an app without a page does not ask. A mount asks it to
	// serve the page instead, for as long as the page is being developed.
	wantPage := own != nil && len(steps.Build) != 0
	mount := ""
	if d.attached && wantPage && len(steps.Serve) != 0 {
		mount = browserURL("", app.resolved.App)
	}
	files, err := listSource(userDir, genDir)
	if err != nil {
		return false, err
	}
	appDigest, pageDigest, err := digestSource(ctx, files, steps.Page)
	if err != nil {
		return false, err
	}
	last := d.sent[app.Name]
	if last.verify != nil {
		if !<-last.verify || last.readySince != readySince(d.session) {
			last = heldSource{}
		}
		last.verify = nil
		d.sent[app.Name] = last
	}
	next := heldSource{page: wantPage, mount: mount, files: appDigest, pageFiles: pageDigest, started: last.started, source: last.source, readySince: last.readySince}
	if next == last {
		return false, nil
	}
	// Neither the app's contract nor its hook depends on what only the page is made from.
	last.pageFiles = next.pageFiles
	pageOnly := next == last
	status := "building"
	if pageOnly {
		status = "updating page"
	}
	opts := syncOptions{
		page:           wantPage,
		mount:          mount,
		hook:           len(steps.Hook) != 0 && !pageOnly && last.started != fp,
		waitCheckpoint: !d.attached,
	}
	next.started = fp
	archive, err := packSourceArchive(ctx, files, true)
	if err != nil {
		return false, err
	}
	defer archive.remove()

	d.output.building(app.Name, status)
	delete(d.sent, app.Name)
	reply, err := d.syncApp(ctx, app.Name, archive, opts)
	if err != nil {
		if targets, _ := typegen.DeclaredTargets(userDir); own == d.contracts[app.Name].served && opts.page && opts.mount == "" && last.started != fp && slices.Contains(targets, typegen.TargetUI) {
			_, alone := d.reloadApp(ctx, app, nil)
			err = cmp.Or(alone, err)
		}
		return !pageOnly, err
	}
	next.source, next.readySince = archive.Digest.String(), readySince(d.session)
	d.sent[app.Name] = next
	_, _ = io.WriteString(d.output.logs(), reply.Output)
	return !pageOnly, nil
}

type sourceFile struct {
	mode      fs.FileMode
	path      string
	held      string // symlink target, or sha256 digest after digestSource
	size      int64
	generated bool
}

const maxMemArchiveBytes = 1 << 20

var (
	zstdEncoderPool = sync.Pool{New: func() any {
		enc, _ := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
		return enc
	}}
	copyBufPool = sync.Pool{New: func() any { return new([32 << 10]byte) }}
)

type packedArchive struct {
	ocispec.Descriptor
	data []byte
	file string
}

func (a packedArchive) open() (io.ReadCloser, error) {
	if a.file != "" {
		return os.Open(a.file)
	}
	return io.NopCloser(bytes.NewReader(a.data)), nil
}

func (a packedArchive) remove() {
	if a.file != "" {
		_ = os.Remove(a.file)
	}
}

type spillWriter struct {
	buf  bytes.Buffer
	file *os.File
	hash hash.Hash
	size int64
}

func (w *spillWriter) Write(p []byte) (int, error) {
	if w.file == nil && w.buf.Len()+len(p) > maxMemArchiveBytes {
		f, err := os.CreateTemp("", "holon-source-")
		if err != nil {
			return 0, err
		}
		if _, err := w.buf.WriteTo(f); err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			return 0, err
		}
		w.file = f
	}
	var n int
	var err error
	if w.file != nil {
		n, err = w.file.Write(p)
	} else {
		n, err = w.buf.Write(p)
	}
	if n > 0 {
		_, _ = w.hash.Write(p[:n])
		w.size += int64(n)
	}
	return n, err
}

func listSource(userRoot, genRoot string) (map[string]sourceFile, error) {
	files := map[string]sourceFile{}
	walk := func(root string, generated bool) error {
		if root == "" {
			return nil
		}
		return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || generated && d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if rel = filepath.ToSlash(rel); rel == "." || rel == runtimecontract.SourcePlanPath {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			switch info.Mode().Type() {
			case fs.ModeDir:
				files[rel] = sourceFile{mode: fs.ModeDir | 0o755, path: p}
			case fs.ModeSymlink:
				target, err := os.Readlink(p)
				if err != nil {
					return err
				}
				files[rel] = sourceFile{mode: fs.ModeSymlink | 0o644, path: p, held: filepath.ToSlash(target), generated: generated}
			case 0:
				perm := fs.FileMode(0o644)
				if info.Mode().Perm()&0o100 != 0 {
					perm = 0o755
				}
				files[rel] = sourceFile{mode: perm, path: p, size: info.Size(), generated: generated}
				if generated {
					for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
						if _, exists := files[dir]; !exists {
							files[dir] = sourceFile{mode: fs.ModeDir | 0o755}
						}
					}
				}
			default:
				return fmt.Errorf("unsupported source entry %s", rel)
			}
			return nil
		})
	}
	if err := walk(userRoot, false); err != nil {
		return nil, err
	}
	return files, walk(genRoot, true)
}

func digestSource(ctx context.Context, files map[string]sourceFile, page []string) (app, pageFiles string, err error) {
	pageMatcher, pErr := patternmatcher.New(page)
	typeMatcher, tErr := patternmatcher.New(typegen.TypeOnly)
	if err = cmp.Or(pErr, tErr); err != nil {
		return "", "", err
	}
	buf := copyBufPool.Get().(*[32 << 10]byte)
	defer copyBufPool.Put(buf)
	fileHash := sha256.New()
	var sum [sha256.Size]byte
	digests := map[bool]digest.Digester{false: digest.SHA256.Digester(), true: digest.SHA256.Digester()}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		file := files[name]
		if file.mode.IsRegular() {
			f, err := os.Open(file.path)
			if err != nil {
				return "", "", err
			}
			fileHash.Reset()
			_, copyErr := io.CopyBuffer(fileHash, f, buf[:])
			if err := errors.Join(copyErr, f.Close()); err != nil {
				return "", "", err
			}
			file.held = "sha256:" + hex.EncodeToString(fileHash.Sum(sum[:0]))
			files[name] = file
		}
		if file.generated {
			if skip, err := typeMatcher.MatchesOrParentMatches(name); err != nil || skip {
				if err != nil {
					return "", "", err
				}
				continue
			}
		}
		inPage, err := pageMatcher.MatchesOrParentMatches(name)
		if err != nil {
			return "", "", err
		}
		_, _ = fmt.Fprintf(digests[inPage].Hash(), "%q %v %q %t\n", name, file.mode, file.held, file.generated)
	}
	return digests[false].Digest().String(), digests[true].Digest().String(), nil
}

func packSourceArchive(ctx context.Context, files map[string]sourceFile, includePlan bool) (archive packedArchive, err error) {
	sw := &spillWriter{hash: sha256.New()}
	defer func() {
		if sw.file != nil {
			err = errors.Join(err, sw.file.Close())
			if err != nil {
				_ = os.Remove(sw.file.Name())
			}
		}
	}()

	enc := zstdEncoderPool.Get().(*zstd.Encoder)
	enc.Reset(sw)
	tw := tar.NewWriter(enc)
	buf := copyBufPool.Get().(*[32 << 10]byte)
	defer copyBufPool.Put(buf)

	paths := make([]string, 0, len(files)+1)
	var generated []string
	for p, f := range files {
		paths = append(paths, p)
		if f.generated {
			generated = append(generated, p)
		}
	}
	var planBytes []byte
	if includePlan {
		slices.Sort(generated)
		if planBytes, err = json.Marshal(runtimecontract.SourcePlan{Generated: generated}); err != nil {
			enc.Reset(nil)
			zstdEncoderPool.Put(enc)
			return archive, err
		}
		paths = append(paths, runtimecontract.SourcePlanPath)
	}
	slices.SortFunc(paths, func(a, b string) int {
		ka, kb := a, b
		if files[a].mode.IsDir() {
			ka += "/"
		}
		if files[b].mode.IsDir() {
			kb += "/"
		}
		return strings.Compare(ka, kb)
	})
	epoch := time.Unix(0, 0).UTC()
	for _, p := range paths {
		if err = ctx.Err(); err != nil {
			break
		}
		if p == runtimecontract.SourcePlanPath {
			if err = tw.WriteHeader(&tar.Header{Name: p, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(planBytes)), ModTime: epoch}); err == nil {
				_, err = tw.Write(planBytes)
			}
		} else {
			f := files[p]
			hdr := &tar.Header{Name: p, Mode: int64(f.mode.Perm()), ModTime: epoch}
			switch f.mode.Type() {
			case fs.ModeDir:
				hdr.Typeflag, hdr.Name = tar.TypeDir, p+"/"
				err = tw.WriteHeader(hdr)
			case fs.ModeSymlink:
				hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, f.held
				err = tw.WriteHeader(hdr)
			default:
				hdr.Typeflag, hdr.Size = tar.TypeReg, f.size
				if err = tw.WriteHeader(hdr); err == nil {
					if src, openErr := os.Open(f.path); openErr != nil {
						err = openErr
					} else {
						n, copyErr := io.CopyBuffer(tw, io.LimitReader(src, f.size), buf[:])
						err = errors.Join(copyErr, src.Close())
						if err == nil && n != f.size {
							err = fmt.Errorf("source file %s changed size while archiving", p)
						}
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	err = errors.Join(err, tw.Close(), enc.Close())
	enc.Reset(nil)
	if err != nil {
		return archive, err
	}
	zstdEncoderPool.Put(enc)
	archive.MediaType, archive.Digest, archive.Size = runtimecontract.SourceMediaType, digest.NewDigest(digest.SHA256, sw.hash), sw.size
	if sw.file != nil {
		archive.file = sw.file.Name()
	} else {
		archive.data = sw.buf.Bytes()
	}
	return archive, nil
}

type syncOptions struct {
	page, hook, waitCheckpoint bool
	mount                      string
}

func (d *devLoop) syncApp(ctx context.Context, app string, archive packedArchive, opts syncOptions) (runtimecontract.SyncReply, error) {
	defer d.output.measure(app, "sync")()
	reply, err := d.manager.postSync(ctx, d.session.Name, app, archive, opts)
	if failure, ok := errors.AsType[*httpError](err); ok &&
		failure.StatusCode == http.StatusServiceUnavailable &&
		failure.Code != "storage_exhausted" {
		return d.manager.postSync(ctx, d.session.Name, app, archive, opts)
	}
	return reply, err
}

func (m *Client) postSync(ctx context.Context, session, app string, archive packedArchive, opts syncOptions) (runtimecontract.SyncReply, error) {
	token, err := m.bearerToken(ctx, "")
	if err != nil {
		return runtimecontract.SyncReply{}, err
	}
	body, err := archive.open()
	if err != nil {
		return runtimecontract.SyncReply{}, err
	}
	defer func() { _ = body.Close() }()
	q := url.Values{}
	if opts.page {
		q.Set("page", "1")
	}
	if opts.mount != "" {
		q.Set("mount", opts.mount)
	}
	if opts.hook {
		q.Set("hook", "1")
	}
	if opts.waitCheckpoint {
		q.Set("waitCheckpoint", "1")
	}
	endpoint := path.Join(protocol.APIPathSessions, session, "apps", app, "source")
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	var reply runtimecontract.SyncReply
	return reply, m.send(ctx, protocol.DevHost, http.MethodPost, endpoint, token, runtimecontract.SourceMediaType, body, archive.Size, 5*time.Minute, maxHTTPBody, &reply)
}

func (d *devLoop) resume(ctx context.Context, desired protocol.AppsRequest) (func(), error) {
	var saved map[string]savedSource
	data, _ := clientutil.ReadRegularFile(d.manager.sessionRecordPath(d.manifest, d.apps)+sentSuffix, "", maxHTTPBody)
	_ = json.Unmarshal(data, &saved)
	verifyCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	session := d.session.Name
	for name, s := range saved {
		check := make(chan bool, 1)
		d.sent[name] = heldSource{page: s.Page, files: s.Files, pageFiles: s.PageFiles, started: s.Started, source: s.Source, readySince: s.ReadySince, verify: check}
		wg.Go(func() { check <- d.manager.sourceMatches(verifyCtx, session, name, s.Source) })
	}
	return func() { cancel(); wg.Wait() }, d.update(ctx, desired)
}

func readySince(session protocol.SessionResponse) protocol.Time {
	condition := session.Condition(protocol.ConditionReady)
	if condition.Status != protocol.ConditionTrue {
		return protocol.Time{}
	}
	return condition.LastTransitionTime
}

// sourceMatches validates the session's recorded checkpoint against source via [RFC 9110 §13.1.2].
//
// [RFC 9110 §13.1.2]: https://www.rfc-editor.org/rfc/rfc9110.html#section-13.1.2
func (m *Client) sourceMatches(ctx context.Context, session, app, source string) bool {
	token, err := m.bearerToken(ctx, "")
	if err != nil {
		return false
	}
	origin, _ := protocol.HostOrigin(m.baseURL, protocol.DevHost, "")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+path.Join(protocol.APIPathSessions, session, "apps", app, "source"), nil)
	if err != nil {
		return false
	}
	request.Header.Set("If-None-Match", `"`+source+`"`)
	request.Header.Set(protocol.HeaderInstallationUID, m.info.Installation.UID)
	response, err := m.clientWithTimeout(defaultHTTPTimeout).Do(clientutil.Bearer(request, origin, token))
	if err != nil {
		return false
	}
	_ = response.Body.Close()
	return response.StatusCode == http.StatusNotModified
}
