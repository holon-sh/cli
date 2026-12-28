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
	"oras.land/oras-go/v2/registry/remote"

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
	// smallOverlay is how large an overlay over a base may be, packed, however small the base is. It takes 100 ms at
	// 20 Mbit/s, which is not worth sending the whole source for a new base.
	smallOverlay = 256 << 10
	// sourceRecordSuffix follows the path of a session's record in that of the record of its sources.
	sourceRecordSuffix = ".sources"
)

var errUnstarted = errors.New("an app did not start from its source")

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
	stale              bool // a contract may have changed since types were last generated
	bases              map[string]baseOverlay
	uploads            map[string]*imageUpload
	sent               map[string]heldSource
	pushed             map[string]pushedSource // kept for the next run too
	hooked             map[string]string
	prepared           map[string]*typegen.Prepared
	served             map[string]bool
	unlock             func()
}

// heldSource is what an app's pod was last sent. It is empty for an app that an earlier run sent.
type heldSource struct {
	page  bool   // whether the pod was asked for the page
	mount string // where the pod was asked to serve it
	// files digests the source without what only the page is made from, which pageFiles digests.
	files, pageFiles string
}

// changesPage reports whether next differs from h only in what the page is made from, on which neither the app's
// contract nor its hook depends.
func (h heldSource) changesPage(next heldSource) bool {
	changed := h.pageFiles != next.pageFiles
	h.pageFiles = next.pageFiles
	return changed && h == next
}

// pushedSource is the last reload that an app's pod did, and the digests that heldSource has of its source. Whether the
// pod still runs that is for the pod to tell: it answers the same reload at once if it does. The hook is left out, because
// nothing tells whether another one ran since. The first reload of each run asks for it, which starts the app again.
type pushedSource struct {
	runtimecontract.Reload
	Files     string `json:"files"`
	PageFiles string `json:"pageFiles"`
}

func (p pushedSource) held() heldSource { return heldSource{p.Page, p.Mount, p.Files, p.PageFiles} }

// sourceRecord is what a run leaves to the next one about the apps of its session, which the UID tells from another
// session of the same name.
type sourceRecord struct {
	Session string                  `json:"session"`
	Apps    map[string]pushedSource `json:"apps"`
}

// baseOverlay is the last whole overlay that this run pushed for an app, which later saves can lie over.
type baseOverlay struct {
	ocispec.Descriptor
	files map[string]sourceFile
}

type sessionRead struct {
	session protocol.SessionResponse
	err     error
}

func (d *devLoop) filterApps(drop func(manifestApp) bool) []manifestApp {
	return slices.DeleteFunc(slices.Clone(d.manifest.Apps), drop)
}

func (d *devLoop) markBuilding(apps []protocol.App) {
	d.rollout, d.stale = true, true
	for _, app := range apps {
		d.output.status(app.Name, "building", ansi.ProgramStateWorking)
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
			input := protocol.SessionLogsRequest{Since: d.started.Format(time.RFC3339Nano)}
			input.Session = session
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
				d.rollout = false
				started := d.regenerate(ctx)
				d.output.finishApps(true)
				if started {
					if err := d.output.endpoints(stdout, "Ready", d.manager, d.session.Name, d.manifest.Apps, false); err != nil {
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
	d.rollout = false
	d.output.finishApps(false)
	return nil
}

func (d *devLoop) rebuild(ctx context.Context, change devChange) bool {
	rewatch := false
	if change.manifest || d.unapplied {
		redeployed, watchChanged, err := d.apply(ctx, change.contexts)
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
	if len(change.contexts) != 0 && d.reload(ctx, d.filterApps(func(app manifestApp) bool { return !change.contexts[app.Path] })) && d.stale && !d.rollout {
		d.regenerate(ctx)
	}
	if !d.rollout {
		d.output.finishApps(true)
	}
	return rewatch
}

func (d *devLoop) recordSession() {
	_ = writePrivateFile(d.manager.sessionRecordPath(d.manifest, d.apps), true, []byte(d.session.Name))
	d.recordSources()
}

// recordSources writes beside the session's name, which is all that an older holon expects of that file.
func (d *devLoop) recordSources() {
	data, _ := json.Marshal(sourceRecord{d.session.UID, d.pushed})
	_ = writePrivateFile(d.manager.sessionRecordPath(d.manifest, d.apps)+sourceRecordSuffix, true, data)
}

// recordedSources returns what recordSources left beside record about the session with uid. Without it every app's source
// is pushed.
func recordedSources(record, uid string) map[string]pushedSource {
	var left sourceRecord
	data, err := clientutil.ReadRegularFile(record+sourceRecordSuffix, "", 0)
	if err != nil || json.Unmarshal(data, &left) != nil || left.Session != uid || left.Apps == nil {
		return map[string]pushedSource{}
	}
	return left.Apps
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

func (d *devLoop) apply(ctx context.Context, changed map[string]bool) (bool, bool, error) {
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
	for _, app := range resolved.Apps {
		if app.Path == "" {
			continue
		}
		i := slices.IndexFunc(d.manifest.Apps, func(old manifestApp) bool { return old.Name == app.Name })
		if i < 0 || d.manifest.Apps[i].Path != app.Path || changed[app.Path] {
			delete(d.sent, app.Name)
			delete(d.prepared, app.Name)
			delete(d.served, app.Name)
		}
	}
	d.manifest = resolved
	d.apps = apps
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
		protocol.AppRequest{SessionRequest: protocol.SessionRequest{Session: session}, App: app}, answer)
}

func (m *Client) appDocument(ctx context.Context, session, app string) (*typegen.Document, error) {
	answer, err := m.appContract(ctx, session, app)
	if err != nil {
		return nil, err
	}
	return answer.Document(app)
}

func (d *devLoop) regenerate(ctx context.Context) bool {
	err := d.generate(ctx)
	d.stale = err != nil
	if errors.Is(err, errUnstarted) {
		return false
	}
	d.output.problem("MCP types", err)
	return true
}

func (d *devLoop) clearSeeded() bool {
	seeded := len(d.sent)
	maps.DeleteFunc(d.sent, func(_ string, sent heldSource) bool { return sent == heldSource{} })
	return len(d.sent) != seeded
}

func (d *devLoop) generate(ctx context.Context) error {
	failed := map[string]bool{}
restart:
	for {
		served, pending := map[string]*typegen.Served{}, map[string]bool{}
		for _, app := range d.manifest.Apps {
			if failed[app.Name] {
				continue
			}
			if sent, running := d.sent[app.Name]; running && !app.resolved.Binding {
				if answer, err := d.manager.appContract(ctx, d.session.Name, app.Name); err == nil {
					served[app.Name] = answer
				} else if sent != (heldSource{}) {
					return fmt.Errorf("%s: %w", app.Name, err)
				}
			}
			if app.Path != "" && d.sent[app.Name] == (heldSource{}) {
				pending[app.Name] = true
			}
		}
		blocked := func(app manifestApp) bool {
			for name := range app.resolved.expects {
				if pending[name] || failed[name] {
					return true
				}
			}
			return slices.ContainsFunc(app.resolved.Requires, func(r string) bool { return pending[r] || failed[r] })
		}
		if len(pending) > 0 {
			progressed := false
			for _, app := range d.manifest.Apps {
				if !pending[app.Name] || blocked(app) {
					continue
				}
				prepared, err := prepareContracts(ctx, []manifestApp{app}, d.session.Apps, d.buildOptions, d.session.Name, served, nil)
				if err != nil {
					if d.clearSeeded() {
						clear(failed)
						continue restart
					}
					d.output.failed(app.Name, err.Error(), "")
					failed[app.Name] = true
					continue
				}
				d.prepared[app.Name], d.served[app.Name] = prepared, served[app.Name] != nil
				if !d.reload(ctx, []manifestApp{app}) {
					failed[app.Name] = true
					continue
				}
				progressed = true
			}
			if progressed {
				continue
			}
		}
		apps := d.filterApps(func(app manifestApp) bool { return failed[app.Name] || blocked(app) })
		if len(apps) > 0 {
			prepared, err := prepareContracts(ctx, apps, d.session.Apps, d.buildOptions, d.session.Name, served, nil)
			if err != nil {
				if d.clearSeeded() {
					clear(failed)
					continue
				}
				return err
			}
			for _, app := range apps {
				if app.Path != "" {
					d.prepared[app.Name], d.served[app.Name] = prepared, served[app.Name] != nil
				}
			}
			if !d.reload(ctx, apps) {
				return errUnstarted
			}
		}
		if len(failed) > 0 {
			return errUnstarted
		}
		return nil
	}
}

func (d *devLoop) reload(ctx context.Context, apps []manifestApp) bool {
	reloaded := true
	for _, app := range apps {
		if app.Path == "" {
			continue
		}
		err := errors.New("application removed from the session")
		if slices.ContainsFunc(d.session.Apps, func(c protocol.App) bool { return c.Name == app.Name }) {
			err = d.reloadApp(ctx, app)
		}
		if err != nil {
			reason, output := err.Error(), ""
			if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
				reason, output = failure.Message, failure.Output
			}
			d.output.failed(app.Name, reason, output)
			reloaded = false
		}
	}
	return reloaded
}

func (d *devLoop) reloadApp(ctx context.Context, app manifestApp) error {
	defer d.output.measure(app.Name, "reload")()
	root, err := os.MkdirTemp("", "holon-source-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(root) }()
	fp, err := snapshotSource(app, root)
	if err != nil {
		return err
	}
	if prepared := d.prepared[app.Name]; prepared != nil {
		if err := prepared.WriteClients(app.Name, root); err != nil {
			return err
		}
		if meta := prepared.Metadata()[app.Name]; meta != nil {
			for _, alias := range slices.Sorted(maps.Keys(meta.Requires)) {
				fp += "\x00" + alias + "=" + meta.Requires[alias]
			}
		}
	}
	if err := checkSourceEntry(app, root); err != nil {
		return err
	}
	steps, err := recipe.Read(os.DirFS(root), recipe.Development)
	if err != nil {
		return fmt.Errorf("%s: %w", app.Name, err)
	}
	// The pod restarts the app for a page it is asked to build, so an app without a page does not ask. A mount asks it to
	// serve the page instead, for as long as the page is being developed.
	reload := runtimecontract.Reload{Page: d.served[app.Name] && len(steps.Build) != 0}
	if d.attached && reload.Page && len(steps.Serve) != 0 {
		reload.Mount = browserURL("", app.resolved.App)
	}
	files, err := listSource(root)
	if err != nil {
		return err
	}
	if err := digestFiles(ctx, files); err != nil {
		return err
	}
	next := heldSource{page: reload.Page, mount: reload.Mount}
	if next.files, next.pageFiles, err = digestSource(files, steps.Page); err != nil {
		return err
	}
	last := d.sent[app.Name]
	page := last.changesPage(next)
	// A save that changes nothing here may have removed the generated clients, which are then to be written again.
	d.stale = d.stale || !page
	if next == last {
		return nil
	}
	status := "building"
	if page {
		status = "updating page"
	}
	reload.Hook = steps.Hook != nil && !page && d.hooked[app.Name] != fp
	if pushed := d.pushed[app.Name]; pushed.held() == next {
		reload.Source, reload.Base = pushed.Source, pushed.Base
		if d.attached && d.uploads[app.Name] == nil {
			// The next save finds an upload open, as it does after a push.
			d.uploads[app.Name] = d.newUpload(app.Name)
			d.uploads[app.Name].openNext(ctx, app.Name)
		}
	}
	d.output.status(app.Name, status, ansi.ProgramStateWorking)
	result, err := d.send(ctx, app.Name, files, &reload)
	if err != nil {
		delete(d.sent, app.Name)
		delete(d.hooked, app.Name)
		return err
	}
	next.mount = reload.Mount
	d.sent[app.Name] = next
	reload.Hook = false
	if pushed := (pushedSource{reload, next.files, next.pageFiles}); d.attached && pushed != d.pushed[app.Name] {
		// It is written now, and not when the run ends, so that a run that is killed leaves it too.
		d.pushed[app.Name] = pushed
		d.recordSources()
	}
	if steps.Hook == nil {
		delete(d.hooked, app.Name)
	} else {
		d.hooked[app.Name] = fp
	}
	_, _ = io.WriteString(d.output.logs(), result.Output)
	return nil
}

// send has the app's pod do what reload asks with files, which it pushes unless reload names overlays of them already.
func (d *devLoop) send(ctx context.Context, app string, files map[string]sourceFile, reload *runtimecontract.Reload) (result protocol.ReloadAppResult, err error) {
	for named := reload.Source != ""; ; named = false {
		if !named {
			if err = d.pushSource(ctx, app, files, reload); err != nil {
				return result, err
			}
		}
		err = d.manager.postSource(ctx, d.session.Name, app, "source", reload, &result)
		// The pod may have recorded a save that it could not confirm. It then runs that save, and answers at once.
		if failure, ok := errors.AsType[*httpError](err); ok && failure.StatusCode == http.StatusServiceUnavailable {
			err = d.manager.postSource(ctx, d.session.Name, app, "source", reload, &result)
		}
		if !named && reload.Base == "" || HTTPStatus(err) != http.StatusNotFound {
			return result, err
		}
		// The registry may no longer hold what was pushed before. Without a base, the next push is the full overlay.
		delete(d.bases, app)
	}
}

// pushSource pushes files to the app's repository and names them in reload. It sends what differs from the base that is
// there, for as long as that is little, and otherwise all of them, as a new base.
func (d *devLoop) pushSource(ctx context.Context, app string, files map[string]sourceFile, reload *runtimecontract.Reload) error {
	defer d.output.measure(app, "source upload")()
	if base, pushed := d.bases[app]; pushed && d.attached {
		if changes, ok := base.changes(files); ok {
			overlay, err := packOverlay(ctx, changes)
			if err != nil {
				return err
			}
			defer overlay.remove()
			if overlay.Size <= max(base.Size/4, smallOverlay) {
				reload.Source, reload.Base = overlay.Digest.String(), base.Digest.String()
				return d.push(ctx, app, overlay)
			}
		}
	}
	overlay, err := packOverlay(ctx, files)
	if err != nil {
		return err
	}
	defer overlay.remove()
	if err := d.push(ctx, app, overlay); err != nil {
		return err
	}
	reload.Source, reload.Base = overlay.Digest.String(), ""
	d.bases[app] = baseOverlay{overlay.Descriptor, files}
	return nil
}

func (d *devLoop) newUpload(app string) *imageUpload {
	return &imageUpload{buildOptions: d.buildOptions, apps: []string{app}, signedIn: map[string]*remote.Repository{}}
}

// push pushes overlay to the app's repository. An upload whose grant lasts is used for the app's next save too, which then
// asks for no grant, does not sign in again, and finds an upload open. One that failed is not, so that the next save starts
// afresh.
func (d *devLoop) push(ctx context.Context, app string, overlay packedOverlay) error {
	upload := d.uploads[app]
	delete(d.uploads, app)
	if upload == nil || !upload.lasts() {
		upload = d.newUpload(app)
	}
	upload.renewed = false
	if err := upload.pushOverlay(ctx, app, overlay); err != nil {
		return err
	}
	d.uploads[app] = upload
	if d.attached && upload.lasts() {
		upload.openNext(ctx, app)
	}
	return nil
}

// changes returns what an overlay over b has to hold to make files of it: each one that b lacks or holds otherwise, and a
// whiteout for each path of b that is gone. There is no such overlay if one of them is named as a whiteout is.
func (b baseOverlay) changes(files map[string]sourceFile) (map[string]sourceFile, bool) {
	changes := map[string]sourceFile{}
	reserved := func(name string) bool { return strings.Contains("/"+name, "/"+runtimecontract.WhiteoutPrefix) }
	for name, file := range files {
		if file.sourceEntry == b.files[name].sourceEntry {
			continue
		}
		if reserved(name) {
			return nil, false
		}
		changes[name] = file
	}
	for name := range b.files {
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
