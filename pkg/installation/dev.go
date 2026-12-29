package installation

import (
	"archive/tar"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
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
	basesSuffix = ".bases" // of the file beside a session's record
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
	bases              map[string]baseOverlay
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

// heldSource is what an app's pod was last sent. It is empty for an app that an earlier run sent.
type heldSource struct {
	page  bool   // whether the pod was asked for the page
	mount string // where the pod was asked to serve it
	// files digests the source without what only the page is made from, which pageFiles digests.
	files, pageFiles string
	started          string
}

// baseOverlay is the last whole overlay that was sent for an app, which later saves can lie over, also those of later runs.
type baseOverlay struct {
	ocispec.Descriptor
	Files  map[string]string // the sourceEntry at each path
	Served *typegen.Served   `json:",omitempty"` // what the app last answered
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
		if err := d.manager.authorizeOperation(ctx, d.session); err != nil {
			return err
		}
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
	if !d.rollout {
		d.output.finishApps(true)
	}
	return rewatch
}

func (d *devLoop) recordSession() {
	record := d.manager.sessionRecordPath(d.manifest, d.apps)
	_ = writePrivateFile(record, true, []byte(d.session.Name))
	for name, base := range d.bases {
		base.Served = cmp.Or(d.contracts[name].served, base.Served)
		d.bases[name] = base
	}
	bases, _ := json.Marshal(d.bases)
	_ = writePrivateFile(record+basesSuffix, true, bases)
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
	var outside []string
	for _, app := range d.manifest.Apps {
		for _, name := range app.requires() {
			if d.local(name) == nil && !slices.Contains(outside, name) {
				outside = append(outside, name)
			}
		}
	}
	fetched := make([]heldContract, len(outside))
	var wg sync.WaitGroup
	for i, name := range outside {
		wg.Go(func() { fetched[i] = d.read(ctx, name) })
	}
	wg.Wait()
	for i, name := range outside {
		_ = d.recordContract(name, fetched[i])
	}
	for _, app := range d.manifest.Apps {
		if _, sent := d.sent[app.Name]; sent && d.recordContract(app.Name, d.read(ctx, app.Name)) != nil {
			delete(d.sent, app.Name)
		}
	}
	return d.sync(ctx)
}

func (d *devLoop) sync(ctx context.Context) error {
	type buildEvent struct {
		app       manifestApp
		worker    devLoop
		restarted bool
		err       error
	}
	type readEvent struct {
		name     string
		seq      int
		contract heldContract
	}
	turns, reading, latest, recorded := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	running, deferred := map[string]bool{}, map[string]error{}
	pending := func(name string) bool { return d.dirty[name] && turns[name] < 3 && d.local(name) != nil }
	active := func(name string) bool { return running[name] || reading[name] > 0 || pending(name) }
	builds, reads := make(chan buildEvent, len(d.manifest.Apps)), make(chan readEvent)
	launch := func() {
		if ctx.Err() != nil {
			return
		}
		memo := map[string]bool{}
		var blocked func(string) bool
		blocked = func(name string) bool {
			if v, ok := memo[name]; ok {
				return v
			}
			i := slices.IndexFunc(d.manifest.Apps, func(a manifestApp) bool { return a.Name == name })
			v := i >= 0 && slices.ContainsFunc(d.manifest.Apps[i].uses(), func(dep string) bool {
				return active(dep) || blocked(dep)
			})
			memo[name] = v
			return v
		}
		overlaps := func(a string) bool {
			return slices.ContainsFunc(d.manifest.Apps, func(b manifestApp) bool {
				return running[b.Name] && (clientutil.PathInside(a, b.Path) || clientutil.PathInside(b.Path, a))
			})
		}
		for _, app := range d.manifest.Apps {
			if running[app.Name] || blocked(app.Name) {
				continue
			}
			if err := deferred[app.Name]; err != nil {
				delete(deferred, app.Name)
				if !pending(app.Name) {
					reason, output := err.Error(), ""
					if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
						reason, output = failure.Message, failure.Output
					}
					d.output.failed(app.Name, reason, output)
				}
			}
			if !pending(app.Name) || overlaps(app.Path) {
				continue
			}
			turns[app.Name]++
			delete(d.dirty, app.Name)
			delete(d.failed, app.Name)
			running[app.Name] = true
			worker := *d
			worker.bases, worker.sent, worker.contracts = maps.Clone(d.bases), maps.Clone(d.sent), maps.Clone(d.contracts)
			worker.dirty, worker.failed = map[string]bool{}, nil
			go func() {
				restarted, err := worker.build(ctx, app)
				builds <- buildEvent{app, worker, restarted, err}
			}()
		}
	}
	for launch(); len(running) > 0 || len(reading) > 0; launch() {
		select {
		case ev := <-reads:
			if reading[ev.name]--; reading[ev.name] == 0 {
				delete(reading, ev.name)
			}
			if ctx.Err() != nil {
				continue
			}
			if ev.contract.err != nil {
				if ev.seq == latest[ev.name] {
					_ = d.recordContract(ev.name, ev.contract)
				}
				continue
			}
			if ev.seq > recorded[ev.name] {
				recorded[ev.name] = ev.seq
				prevErr := d.contracts[ev.name].err
				_ = d.recordContract(ev.name, ev.contract)
				if ev.seq < latest[ev.name] {
					c := d.contracts[ev.name]
					c.err = prevErr
					d.contracts[ev.name] = c
				}
			}
		case result := <-builds:
			app, worker := result.app, result.worker
			delete(running, app.Name)
			if base, ok := worker.bases[app.Name]; ok {
				d.bases[app.Name] = base
			} else {
				delete(d.bases, app.Name)
			}
			if sent, ok := worker.sent[app.Name]; ok {
				d.sent[app.Name] = sent
			} else {
				delete(d.sent, app.Name)
			}
			if contract, ok := worker.contracts[app.Name]; ok {
				_ = d.recordContract(app.Name, contract)
			}
			if ctx.Err() != nil {
				continue
			}
			if result.restarted {
				for _, name := range app.requires() {
					if d.local(name) != nil {
						continue
					}
					latest[name]++
					seq := latest[name]
					reading[name]++
					go func() { reads <- readEvent{name, seq, d.read(ctx, name)} }()
				}
			}
			if result.err == nil {
				for _, user := range d.manifest.Apps {
					if result.restarted && d.failed[user.Name] && slices.Contains(user.uses(), app.Name) {
						d.dirty[user.Name] = true
					}
				}
				continue
			}
			d.failed[app.Name] = true
			deferred[app.Name] = result.err
		}
	}
	clear(d.dirty)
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

func (app manifestApp) uses() []string {
	return slices.Concat(app.resolved.Requires, app.resolved.Bindings)
}

func (d *devLoop) build(ctx context.Context, app manifestApp) (restarted bool, err error) {
	if app.Path == "" {
		return false, nil
	}
	for _, name := range app.resolved.Requires {
		if d.local(name) != nil && d.contracts[name].served == nil {
			return false, fmt.Errorf("it requires %s, which has not started", name)
		}
	}
	if !slices.ContainsFunc(d.session.Apps, func(c protocol.App) bool { return c.Name == app.Name }) {
		return false, errors.New("application removed from the session")
	}
	own := cmp.Or(d.contracts[app.Name].served, d.bases[app.Name].Served)
	restarted, err = d.reloadApp(ctx, app, own)
	if err != nil && own != d.contracts[app.Name].served {
		// The app does not start with what it answered in an earlier session, so it goes without.
		again, alone := d.reloadApp(ctx, app, nil)
		restarted, err = restarted || again, alone
	}
	if _, runs := d.sent[app.Name]; restarted && runs && !app.resolved.Binding {
		if unread := d.recordContract(app.Name, d.read(ctx, app.Name)); unread != nil {
			delete(d.sent, app.Name)
			err = cmp.Or(err, unread)
		}
	}
	return restarted, err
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

func (d *devLoop) recordContract(name string, next heldContract) error {
	last := d.contracts[name]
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
	for _, name := range app.resolved.Requires {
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
	root, err := os.MkdirTemp("", "holon-source-")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.RemoveAll(root) }()
	fp, err := snapshotSource(app, root)
	if err != nil {
		return false, err
	}
	if prepared != nil {
		if err := prepared.WriteClients(app.Name, root); err != nil {
			return false, err
		}
		if own == d.contracts[app.Name].served {
			if err := prepared.Write(io.Discard); err != nil {
				return false, err
			}
		}
		fp += fmt.Sprint(prepared.Metadata()[app.Name].Requires)
	}
	if err := checkSourceEntry(app, root); err != nil {
		return false, err
	}
	steps, err := recipe.Read(os.DirFS(root), recipe.Development)
	if err != nil {
		return false, fmt.Errorf("%s: %w", app.Name, err)
	}
	// The pod restarts the app for a page it is asked to build, so an app without a page does not ask. A mount asks it to
	// serve the page instead, for as long as the page is being developed.
	reload := runtimecontract.ReloadRequest{Page: own != nil && len(steps.Build) != 0}
	if d.attached && reload.Page && len(steps.Serve) != 0 {
		reload.Mount = browserURL("", app.resolved.App)
	}
	files, err := listSource(root)
	if err != nil {
		return false, err
	}
	if err := digestFiles(ctx, files); err != nil {
		return false, err
	}
	last := d.sent[app.Name]
	next := heldSource{page: reload.Page, mount: reload.Mount, started: last.started}
	if next.files, next.pageFiles, err = digestSource(files, steps.Page); err != nil {
		return false, err
	}
	if next == last {
		return false, nil
	}
	// Neither the app's contract nor its hook depends on what only the page is made from.
	last.pageFiles = next.pageFiles
	page := next == last
	status := "building"
	if page {
		status = "updating page"
	}
	reload.Hook, next.started = steps.Hook != nil && !page && last.started != fp, fp
	d.output.building(app.Name, status)
	delete(d.sent, app.Name)
	result, err := d.send(ctx, app.Name, files, &reload)
	if err != nil {
		if targets, _ := typegen.DeclaredTargets(root); own == d.contracts[app.Name].served && reload.Page && reload.Mount == "" && last.started != fp && slices.Contains(targets, typegen.TargetUI) {
			_, alone := d.reloadApp(ctx, app, nil)
			err = cmp.Or(alone, err)
		}
		return !page, err
	}
	d.sent[app.Name] = next
	_, _ = io.WriteString(d.output.logs(), result.Output)
	return !page, nil
}

// send pushes files and has the app's pod do what reload asks with them.
func (d *devLoop) send(ctx context.Context, app string, files map[string]sourceFile, reload *runtimecontract.ReloadRequest) (result protocol.ReloadAppResult, err error) {
	for {
		_, based := d.bases[app]
		if err = d.pushSource(ctx, app, files, reload); err != nil {
			return result, err
		}
		err = d.manager.postSource(ctx, d.session.Name, app, "source", reload, &result)
		// The pod may have recorded a save that it could not confirm. It then runs that save, and answers at once.
		if failure, ok := errors.AsType[*httpError](err); ok && failure.StatusCode == http.StatusServiceUnavailable {
			err = d.manager.postSource(ctx, d.session.Name, app, "source", reload, &result)
		}
		if !based || HTTPStatus(err) != http.StatusNotFound {
			return result, err
		}
		// The registry may no longer hold the base. Without one, the next push is the full overlay.
		delete(d.bases, app)
	}
}

// pushSource pushes files to the app's repository and names them in reload. It sends what differs from the base that is
// there, for as long as that is little, and otherwise all of them, as a new base.
func (d *devLoop) pushSource(ctx context.Context, app string, files map[string]sourceFile, reload *runtimecontract.ReloadRequest) error {
	defer d.output.measure(app, "source upload")()
	if base, pushed := d.bases[app]; pushed && d.attached {
		if changes, ok := base.changes(files); ok {
			if len(changes) == 0 {
				reload.Source = base.Digest.String()
				return nil
			}
			overlay, err := packOverlay(ctx, changes)
			if err != nil {
				return err
			}
			defer overlay.remove()
			if overlay.Size <= max(base.Size/4, d.session.MaxReloadOverlay) {
				reload.Source, reload.Base = overlay.Digest.String(), base.Digest.String()
				return d.push(ctx, app, overlay, reload)
			}
		}
	}
	overlay, err := packOverlay(ctx, files)
	if err != nil {
		return err
	}
	defer overlay.remove()
	if err := d.push(ctx, app, overlay, reload); err != nil {
		return err
	}
	reload.Source, reload.Base = overlay.Digest.String(), ""
	base := baseOverlay{Descriptor: overlay.Descriptor, Files: map[string]string{}}
	for name, file := range files {
		base.Files[name] = fmt.Sprint(file.sourceEntry)
	}
	d.bases[app] = base
	return nil
}

// push puts overlay in reload if the installation takes one of its size there, and otherwise pushes it to the app's
// repository.
func (d *devLoop) push(ctx context.Context, app string, overlay packedOverlay, reload *runtimecontract.ReloadRequest) (err error) {
	if overlay.Size <= d.session.MaxReloadOverlay {
		reload.Overlay, err = os.ReadFile(overlay.file)
		return err
	}
	reload.Overlay = nil
	upload := &imageUpload{buildOptions: d.buildOptions, apps: []string{app}}
	return upload.pushOverlay(ctx, app, overlay)
}

// changes returns what an overlay over b has to hold to make files of it: each one that b lacks or holds otherwise, and a
// whiteout for each path of b that is gone. There is no such overlay if one of them is named as a whiteout is.
func (b baseOverlay) changes(files map[string]sourceFile) (map[string]sourceFile, bool) {
	changes := map[string]sourceFile{}
	reserved := func(name string) bool { return strings.Contains("/"+name, "/"+runtimecontract.WhiteoutPrefix) }
	for name, file := range files {
		if fmt.Sprint(file.sourceEntry) == b.Files[name] {
			continue
		}
		if reserved(name) {
			return nil, false
		}
		changes[name] = file
	}
	for name := range b.Files {
		// What was below a path goes with it, whether that path is gone or no longer a directory.
		dir, file := path.Split(name)
		if _, stays := files[name]; stays || dir != "" && !files[path.Dir(name)].mode.IsDir() {
			continue
		}
		if reserved(name) {
			return nil, false
		}
		changes[dir+runtimecontract.WhiteoutPrefix+file] = sourceFile{}
	}
	return changes, true
}

// sourceEntry is what an overlay holds at a path: a directory, a link and where it points, or a file and its bytes' digest.
type sourceEntry struct {
	mode fs.FileMode
	held string // empty for a file until digestFiles
}

// sourceFile is a file, link or directory of a source. The zero value stands for an empty file, as a whiteout is.
type sourceFile struct {
	sourceEntry
	path string
	info fs.FileInfo
}

// listSource returns what roots hold, where a path in several roots is the first one's. An overlay gives everyone the
// permissions of a file's owner, but for writing.
func listSource(roots ...string) (map[string]sourceFile, error) {
	files := map[string]sourceFile{}
	for _, root := range roots {
		if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if rel = filepath.ToSlash(rel); rel == "." || files[rel].info != nil {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			owner := info.Mode().Perm() & 0o700
			mode := info.Mode().Type() | owner | owner>>3&0o050 | owner>>6&0o005
			file := sourceFile{sourceEntry{mode: mode}, p, info}
			if mode.Type() == fs.ModeSymlink {
				file.held, err = os.Readlink(p)
			}
			files[rel] = file
			return err
		}); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func digestFiles(ctx context.Context, files map[string]sourceFile) error {
	for name, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !file.mode.IsRegular() {
			continue
		}
		f, err := os.Open(file.path)
		if err != nil {
			return err
		}
		sum, err := digest.SHA256.FromReader(f)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		file.held = sum.String()
		files[name] = file
	}
	return nil
}

// digestSource digests files split between what only the page is made from and the rest, leaving type-only files out of both.
func digestSource(files map[string]sourceFile, page []string) (app, pageFiles string, err error) {
	pageMatcher, pErr := patternmatcher.New(page)
	typeMatcher, tErr := patternmatcher.New(typegen.TypeOnly)
	if err = cmp.Or(pErr, tErr); err != nil {
		return "", "", err
	}
	digests := map[bool]digest.Digester{false: digest.SHA256.Digester(), true: digest.SHA256.Digester()}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		skip, sErr := typeMatcher.MatchesOrParentMatches(name)
		inPage, mErr := pageMatcher.MatchesOrParentMatches(name)
		if err = cmp.Or(sErr, mErr); err != nil {
			return "", "", err
		}
		if !skip {
			_, _ = fmt.Fprintf(digests[inPage].Hash(), "%q %v %q\n", name, files[name].mode, files[name].held)
		}
	}
	return digests[false].Digest().String(), digests[true].Digest().String(), nil
}

func writeStableTar(ctx context.Context, w io.Writer, files map[string]sourceFile) error {
	tw := tar.NewWriter(w)
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := files[rel]
		if e.info == nil {
			if err := tw.WriteHeader(&tar.Header{Name: rel, Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}); err != nil {
				return err
			}
			continue
		}
		hdr, err := tar.FileInfoHeader(e.info, e.held)
		if err != nil {
			return err
		}
		hdr.Name, hdr.Mode, hdr.ModTime = rel, int64(e.mode.Perm()), time.Unix(0, 0)
		hdr.AccessTime, hdr.ChangeTime, hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname, hdr.PAXRecords = time.Time{}, time.Time{}, 0, 0, "", "", nil
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if e.info.Mode().IsRegular() {
			f, err := os.Open(e.path)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			if err := errors.Join(copyErr, f.Close()); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

// packedOverlay is an overlay in a file of its own.
type packedOverlay struct {
	ocispec.Descriptor
	file string
}

func (o packedOverlay) remove() { _ = os.Remove(o.file) }

func packOverlay(ctx context.Context, files map[string]sourceFile) (overlay packedOverlay, err error) {
	file, err := os.CreateTemp("", "holon-overlay-")
	if err != nil {
		return overlay, err
	}
	overlay.file = file.Name()
	defer func() {
		if err = errors.Join(err, file.Close()); err != nil {
			overlay.remove()
		}
	}()
	digester := digest.SHA256.Digester()
	compressed, err := zstd.NewWriter(io.MultiWriter(file, digester.Hash()), zstd.WithEncoderConcurrency(1))
	if err == nil {
		err = errors.Join(writeStableTar(ctx, compressed, files), compressed.Close())
	}
	if err != nil {
		return overlay, err
	}
	overlay.MediaType, overlay.Digest = runtimecontract.OverlayMediaType, digester.Digest()
	overlay.Size, err = file.Seek(0, io.SeekCurrent)
	return overlay, err
}

// postSource asks the app's pod to do what body says with an overlay in the app's repository.
func (m *Client) postSource(ctx context.Context, session, app, route string, body, result any) error {
	token, err := m.bearerToken(ctx, "")
	if err != nil {
		return err
	}
	return m.sendJSON(ctx, protocol.DevHost, path.Join(protocol.APIPathSessions, session, "apps", app, route), token, body, result)
}
