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
	"iter"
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
	"golang.org/x/sync/errgroup"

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
)

var errRedeclared = errors.New("an app declares something else than it did")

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
	dirty              map[string]bool
	failed             map[string]error
	contracts          map[string]heldContract
	unlock             func()
}

type heldContract struct {
	served   *typegen.Served
	document *typegen.Document
	err      error
}

// heldSource is what an app's pod was last sent. It is empty for an app that an earlier run sent.
type heldSource struct {
	entry                     string // the entry that its path named
	page                      bool   // whether the pod was asked for the page
	mount                     string // where the pod was asked to serve it
	files, pageFiles, started string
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
				_ = d.manager.Call(ctx, protocol.ToolRenewSession, protocol.SessionRequest{Session: session}, nil)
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
	var redeclared <-chan error // answers for the apps in saved, by path
	saved, stopReading := map[string]bool{}, func() {}
	compare := func(changed iter.Seq[string]) {
		stopReading()
		for path := range changed {
			saved[path] = true
		}
		reading, stop := context.WithCancel(ctx)
		read, now, paths := make(chan error, 1), *d, maps.Clone(saved)
		background.Go(func() { read <- now.redeclared(reading, paths) })
		redeclared, stopReading = read, stop
	}
	// A new watcher has not heard of what was saved after its apps were read.
	compare(maps.Keys(watcher.contexts))
	for ctx.Err() == nil {
		if d.rollout {
			ready, err := SessionReady(d.session)
			if err != nil {
				return err
			}
			if ready {
				_ = d.start(ctx)
				d.output.finishApps(true)
				if len(d.failed) == 0 {
					if err := d.output.endpoints(stdout, "Ready", d.manager, d.session.Name, d.manifest.Apps); err != nil {
						return err
					}
				}
			}
		}
		reportSessionProgress(d.session, d.output, d.rollout)
		changes, declared, rewatch := watcher.changes, redeclared, false
		if lifecyclePending(d.session) {
			changes, declared = nil, nil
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
			if change.manifest {
				stopReading()
				redeclared = nil
			} else {
				compare(maps.Keys(change.contexts))
			}
			rewatch = d.rebuild(ctx, change)
		case err := <-declared:
			stopRead()
			clear(saved)
			if errors.Is(err, errRedeclared) {
				rewatch = d.rebuild(ctx, devChange{manifest: true})
			} else if err != nil {
				d.unapplied = true
				d.output.problem("manifest", err)
			}
		}
		if rewatch {
			next, err := newDevWatcher(d.manifest, d.watch, d.output)
			if err != nil {
				return err
			}
			_ = watcher.Close()
			watcher = next
			compare(maps.Keys(watcher.contexts))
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
	if change.manifest {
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
	if !d.rollout {
		d.output.finishApps(true)
	}
	return rewatch
}

// redeclared returns errRedeclared if an app in saved, by its path, declares something else than it did. Saves do not wait for
// it, since Holon first installs the app, and few saves change what one declares. Then apply has nothing left to wait for.
func (d *devLoop) redeclared(ctx context.Context, saved map[string]bool) error {
	if d.unapplied {
		_, _, err := d.resolve(ctx)
		return cmp.Or(err, errRedeclared)
	}
	describe := d.describe(d.manifest)
	group, ctx := errgroup.WithContext(ctx)
	for _, app := range d.manifest.Apps {
		if saved[app.Path] {
			group.Go(func() error {
				declared, err := describe(ctx, app)
				if err != nil {
					return fmt.Errorf("%s: %w", app.Name, err)
				}
				if !reflect.DeepEqual(declared.Descriptor, app.resolved.descriptor) {
					return errRedeclared
				}
				return nil
			})
		}
	}
	return group.Wait()
}

func (d *devLoop) recordSession() {
	record := d.manager.sessionRecordPath(d.manifest, d.apps)
	_ = writePrivateFile(record, true, []byte(d.session.Name))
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

// resolve reads the project as it is now.
func (d *devLoop) resolve(ctx context.Context) (manifestSpec, []string, error) {
	file := ""
	if d.manifest.startDir == "" {
		file = d.manifest.file
	}
	manifest, err := resolveManifestFile(file, d.manifest.startDir)
	if err != nil {
		return manifest, nil, err
	}
	if err := d.checkOrigin(manifest); err != nil {
		return manifest, nil, err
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
		return manifest, nil, err
	}
	resolved, err := resolveManifest(ctx, d.buildOptions, manifest, d.session.Apps, apps...)
	return resolved, apps, err
}

func (d *devLoop) apply(ctx context.Context) (bool, bool, error) {
	resolved, apps, err := d.resolve(ctx)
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
	return answer, m.Call(ctx, protocol.ToolGetAppContract,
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
	for _, name := range d.outside(d.manifest.Apps...) {
		d.dirty[name] = true
	}
	for _, app := range d.manifest.Apps {
		if _, sent := d.sent[app.Name]; sent {
			own := d.read(ctx, app.Name)
			d.recordContract(app.Name, own)
			if own.err != nil {
				delete(d.sent, app.Name)
			}
		}
	}
	return d.sync(ctx)
}

func (d *devLoop) sync(ctx context.Context) error {
	const ownTurns, allTurns = 3, 4
	turns, busy, done := map[string]int{}, map[string]bool{}, make(chan func())
	outside := d.outside(d.manifest.Apps...)
	unsettled := func(name string) bool { return busy[name] || d.dirty[name] }
	again := func(app string, limit int) { d.dirty[app] = d.dirty[app] || turns[app] < limit }
	record := func(name string, contract heldContract) (changed bool) {
		changed = d.recordContract(name, contract)
		for _, user := range d.manifest.Apps {
			if changed && slices.Contains(user.uses(), name) {
				again(user.Name, allTurns)
			}
		}
		return changed
	}
	begin := func(name string, work func() (merge func())) {
		busy[name] = true
		delete(d.dirty, name)
		go func() {
			merge := work()
			done <- func() { delete(busy, name); merge() }
		}()
	}
	build := func(app manifestApp) {
		turns[app.Name]++
		delete(d.failed, app.Name)
		worker := *d
		worker.sent, worker.contracts = maps.Clone(d.sent), maps.Clone(d.contracts)
		begin(app.Name, func() func() {
			restarted, err := worker.build(ctx, app)
			return func() {
				delete(d.sent, app.Name)
				if sent, ok := worker.sent[app.Name]; ok {
					d.sent[app.Name] = sent
				}
				if contract, read := worker.contracts[app.Name]; read && record(app.Name, contract) {
					again(app.Name, ownTurns)
				}
				if err != nil {
					d.failed[app.Name] = err
				}
				if !restarted {
					return
				}
				for _, name := range d.outside(app) {
					d.dirty[name] = true
				}
				for _, user := range d.manifest.Apps {
					if err == nil && (d.failed[user.Name] != nil || busy[user.Name]) && slices.Contains(user.uses(), app.Name) {
						again(user.Name, allTurns)
					}
				}
			}
		})
	}
	launch := func() {
		for _, name := range outside {
			if d.dirty[name] && !busy[name] {
				begin(name, func() func() {
					contract := d.read(ctx, name)
					return func() { record(name, contract) }
				})
			}
		}
		for _, app := range d.manifest.Apps {
			sharesPath := func(o manifestApp) bool {
				return busy[o.Name] && (clientutil.PathInside(app.Path, o.Path) || clientutil.PathInside(o.Path, app.Path))
			}
			if d.dirty[app.Name] && !busy[app.Name] && !slices.ContainsFunc(d.needs(app), unsettled) && !slices.ContainsFunc(d.manifest.Apps, sharesPath) {
				build(app)
			}
		}
	}
	for launch(); len(busy) > 0; launch() {
		(<-done)()
	}
	for _, app := range d.manifest.Apps {
		if err := d.failed[app.Name]; err != nil && turns[app.Name] > 0 {
			reason, output := err.Error(), ""
			if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
				reason, output = failure.Message, failure.Output
			}
			d.output.failed(app.Name, reason, output)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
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

func (d *devLoop) needs(app manifestApp) []string {
	names := app.declared()
	for i := 0; i < len(names); i++ {
		for _, used := range d.manifest.Apps {
			if used.Name == names[i] {
				names = append(names, slices.DeleteFunc(used.declared(), func(name string) bool { return slices.Contains(names, name) })...)
			}
		}
	}
	return names
}

func (d *devLoop) build(ctx context.Context, app manifestApp) (restarted bool, err error) {
	if app.Path == "" {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, name := range app.uses() {
		if d.local(name) != nil && d.contracts[name].served == nil {
			return false, fmt.Errorf("not updated, because %s failed", name)
		}
	}
	if !slices.ContainsFunc(d.session.Apps, func(c protocol.App) bool { return c.Name == app.Name }) {
		return false, errors.New("application removed from the session")
	}
	own := d.contracts[app.Name].served
	restarted, err = d.reloadApp(ctx, app, own)
	if _, runs := d.sent[app.Name]; restarted && runs {
		d.contracts[app.Name] = d.read(ctx, app.Name)
		if unread := d.contracts[app.Name].err; unread != nil {
			delete(d.sent, app.Name)
			err = cmp.Or(err, unread)
		}
	}
	return restarted, err
}

func (d *devLoop) outside(apps ...manifestApp) (names []string) {
	for _, app := range apps {
		names = append(names, app.uses()...)
	}
	slices.Sort(names)
	return slices.DeleteFunc(slices.Compact(names), func(name string) bool { return d.local(name) != nil })
}

func (d *devLoop) read(ctx context.Context, name string) (next heldContract) {
	if next.served, next.err = d.manager.appContract(ctx, d.session.Name, name); next.err == nil {
		next.document, next.err = next.served.Document(name)
	}
	if app := d.local(name); app != nil && next.err == nil {
		next.err = d.check(ctx, *app, next.served)
	}
	return next
}

func (d *devLoop) recordContract(name string, next heldContract) (changed bool) {
	last := d.contracts[name]
	if next.err != nil {
		next.served, next.document = last.served, last.document
	}
	d.contracts[name] = next
	return !reflect.DeepEqual(next.served, last.served)
}

func (d *devLoop) check(ctx context.Context, app manifestApp, served *typegen.Served) error {
	findings, err := served.Check(app.resolved.Access.Tools)
	if err == nil {
		d.output.findings(app.Name, findings)
		_, err = d.clients(ctx, app, served)
	}
	return err
}

func (d *devLoop) clients(ctx context.Context, app manifestApp, own *typegen.Served) (*typegen.Prepared, error) {
	consumer, err := typegen.AppConsumer(app.Name, app.Source(), true)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", app.Name, err)
	}
	consumer.Descriptor = app.resolved.descriptor
	if consumer.Server.Served = own; own == nil {
		consumer.Server, consumer.ServerUnread = typegen.Path{}, consumer.Server.Dir != ""
	}
	for _, name := range app.uses() {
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
	userDir, err := os.MkdirTemp("", "holon-source-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(userDir) }()
	fp, err := snapshotSource(app, userDir)
	if err != nil {
		return false, err
	}
	genDir, err := os.MkdirTemp("", "holon-generated-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(genDir) }()
	if err := prepared.WriteClients(app.Name, genDir); err != nil {
		return false, err
	}
	if own == d.contracts[app.Name].served {
		if err := prepared.Write(io.Discard); err != nil {
			return false, err
		}
	}
	for _, name := range app.uses() {
		fp += name + cmp.Or(d.contracts[name].document, &typegen.Document{}).Digest
	}
	if err := checkSourceEntry(app, userDir); err != nil {
		return false, err
	}
	steps, err := recipe.Read(os.DirFS(userDir), app.Entry, recipe.Development)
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
	next := heldSource{entry: app.Entry, page: wantPage, mount: mount, files: appDigest, pageFiles: pageDigest, started: last.started}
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
	archive, err := packSourceArchive(ctx, files, &runtimecontract.SourcePlan{Entry: app.Entry})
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

func packSourceArchive(ctx context.Context, files map[string]sourceFile, plan *runtimecontract.SourcePlan) (archive packedArchive, err error) {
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
	if plan != nil {
		slices.Sort(generated)
		plan.Generated = generated
		if planBytes, err = json.Marshal(plan); err != nil {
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
	token, err := m.bearerToken(ctx, m.console)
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
	endpoint := m.console + path.Join(protocol.APIPathSessions, session, "apps", app, "source")
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	var reply runtimecontract.SyncReply
	return reply, m.send(ctx, http.MethodPost, endpoint, token, runtimecontract.SourceMediaType, body, archive.Size, 5*time.Minute, maxHTTPBody, &reply)
}
