package installation

import (
	"archive/tar"
	"bytes"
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
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry/remote"

	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	devDebounce = 50 * time.Millisecond
	watching    = "Watching for changes."
)

var (
	errUnstarted        = errors.New("an app did not start from its source")
	errSourceSuperseded = errors.New("superseded by a newer save")
	errSourceUnrecorded = errors.New("no answer within a minute")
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
	contexts    map[string][]string
	discoverDir string
	discovered  string
	changes     chan devChange
	output      *progressOutput
	done        chan struct{}
}

func newDevWatcher(manifest manifestSpec, watch func() (fileWatcher, error), output *progressOutput) (_ *devWatcher, err error) {
	watcher, err := watch()
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = watcher.Close()
		}
	}()
	metadata := map[string]bool{}
	if manifest.file != "" {
		metadata[manifest.file] = true
	}
	if !manifest.explicitFile {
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
		watcher: watcher, metadata: metadata, contexts: map[string][]string{}, discovered: fmt.Sprint(manifest.discovered, nil),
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
		if !slices.Contains(w.contexts[canonPath], app.Path) {
			w.contexts[canonPath] = append(w.contexts[canonPath], app.Path)
		}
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
	before := w.discovered
	w.discovered = fmt.Sprint(discoverManifestApps(w.discoverDir))
	return w.discovered != before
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
			for canonRoot, appPaths := range w.contexts {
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
					if slices.Contains([]string{dockerignoreFile, ".gitignore", ".gitmodules", ".git"}, filepath.Base(p)) {
						for _, appPath := range appPaths {
							pending.contexts[appPath] = true
						}
						err = w.watchTree(rules, filepath.Dir(p))
					} else {
						if dir && !below && event.Op.Has(fsnotify.Create) {
							err = w.watchTree(rules, p)
						}
						if !ignored {
							for _, appPath := range appPaths {
								pending.contexts[appPath] = true
							}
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
	auth               ClientConfig
	apps               []string
	watch              func() (fileWatcher, error)
	manifest           manifestSpec
	started            time.Time
	session            protocol.SessionResponse
	attached           bool
	unapplied, rollout bool
	syncs              *bool // what takesSyncs found
	sent               map[string]heldSource
	hooked             map[string]string
	recording          map[string]context.CancelCauseFunc
	records            sync.WaitGroup
	prepared           map[string]*typegen.Prepared
	served             map[string]bool
	unlock             func()
}

// heldSource is the source an app's runtime holds. It is empty for one that an earlier run sent.
type heldSource struct {
	name  string            // what a sync calls it
	files map[string]string // the digest of each file, by its path
}

// devPlan is a plan together with what the runtime is not told of it.
type devPlan struct {
	runtimecontract.Plan
	hook       []string // the pre-deploy hook, which ends Prepare when it runs
	buildsPage bool     // whether Prepare builds the page
}

// pageReads reports whether only the app's page reads the file name.
func (p devPlan) pageReads(name string) bool {
	return p.Page != nil && slices.ContainsFunc(p.Page.Paths, func(only string) bool { return name == only || strings.HasPrefix(name, only+"/") })
}

type sessionRead struct {
	session protocol.SessionResponse
	err     error
}

func (d *devLoop) filterApps(drop func(manifestApp) bool) []manifestApp {
	return slices.DeleteFunc(slices.Clone(d.manifest.Apps), drop)
}

func (d *devLoop) markBuilding(apps []protocol.App) {
	d.rollout = true
	for _, app := range apps {
		d.output.status(app.Name, "building", ansi.ProgramStateWorking)
	}
}

func (d *devLoop) run(ctx context.Context, stdout io.Writer) error {
	openWatcher := func() (*devWatcher, error) {
		w, err := newDevWatcher(d.manifest, d.watch, d.output)
		if err != nil {
			return nil, fmt.Errorf("watch build contexts: %w", err)
		}
		return w, nil
	}
	watcher, err := openWatcher()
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
				next, err := openWatcher()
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
		result <- sessionRead{session, err}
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
		redeployed, watchChanged, err := d.apply(ctx)
		if ctx.Err() != nil {
			return false
		}
		d.unapplied = err != nil
		d.output.problem("manifest", err)
		if redeployed {
			for _, app := range d.manifest.Apps {
				if app.Path != "" && change.contexts[app.Path] {
					delete(d.sent, app.Name)
					delete(d.prepared, app.Name)
					delete(d.served, app.Name)
				}
			}
			return true
		}
		rewatch = watchChanged
	}
	if len(change.contexts) != 0 {
		reloaded, contracts := d.reload(ctx, d.filterApps(func(app manifestApp) bool { return !change.contexts[app.Path] }))
		if reloaded && contracts && !d.rollout {
			d.regenerate(ctx)
		}
	}
	if !d.rollout {
		d.output.finishApps(true)
	}
	return rewatch
}

func (d *devLoop) recordSession() {
	_ = writePrivateFile(d.manager.sessionRecordPath(d.manifest, d.apps), true, []byte(d.session.Name))
}

func (d *devLoop) checkOrigin(manifest manifestSpec) error {
	env := commandenv.Environ(d.auth.Env)
	if d.auth.Origin != "" || commandenv.Value(env, "HOLON_ORIGIN") != "" || d.auth.noManifest {
		return nil
	}
	auth := d.auth
	if manifest.file != "" {
		auth.file = manifest.file
	} else {
		auth.noManifest = true
	}
	dir, err := clientConfigDir(auth.ConfigDir)
	if err != nil {
		return err
	}
	origin, err := resolveOrigin(auth, dir, env)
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
	if d.manifest.explicitFile {
		file = d.manifest.file
	}
	manifest, err := resolveManifestFileIn(file, d.manifest.startDir)
	if err != nil {
		return false, false, err
	}
	if err := d.checkOrigin(manifest); err != nil {
		return false, false, err
	}
	manifest.explicitFile = d.manifest.explicitFile
	manifest.implicitApps = d.manifest.implicitApps
	manifest.sources = d.manifest.sources
	manifest.watchManifestDirs = d.manifest.watchManifestDirs
	if !slices.Contains(manifest.watchManifestDirs, d.manifest.baseDir) {
		manifest.watchManifestDirs = append(slices.Clone(manifest.watchManifestDirs), d.manifest.baseDir)
	}
	apps := d.apps
	if manifest.implicitApps {
		apps = nil
		if manifest.defaultApp != "" {
			apps = []string{manifest.defaultApp}
		}
	}
	if err := manifest.discover(apps); err != nil {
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
		if i < 0 || d.manifest.Apps[i].Path != app.Path {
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
	if errors.Is(err, errUnstarted) {
		return false
	}
	d.output.problem("MCP types", err)
	return true
}

func (d *devLoop) clearSeeded() bool {
	seeded := len(d.sent)
	maps.DeleteFunc(d.sent, func(_ string, sent heldSource) bool { return sent.name == "" })
	return len(d.sent) != seeded
}

func (d *devLoop) generate(ctx context.Context) error {
	failed := map[string]bool{}
	for {
		served, pending := map[string]*typegen.Served{}, map[string]bool{}
		for _, app := range d.manifest.Apps {
			if failed[app.Name] {
				continue
			}
			if sent, running := d.sent[app.Name]; running && !app.resolved.Binding {
				if answer, err := d.manager.appContract(ctx, d.session.Name, app.Name); err == nil {
					served[app.Name] = answer
				} else if sent.name != "" {
					return fmt.Errorf("%s: %w", app.Name, err)
				}
			}
			if app.Path != "" && d.sent[app.Name].name == "" {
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
						return d.generate(ctx)
					}
					d.output.failed(app.Name, err.Error(), "")
					failed[app.Name] = true
					continue
				}
				d.prepared[app.Name], d.served[app.Name] = prepared, served[app.Name] != nil
				if reloaded, _ := d.reload(ctx, []manifestApp{app}); !reloaded {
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
					return d.generate(ctx)
				}
				return err
			}
			for _, app := range apps {
				if app.Path != "" {
					d.prepared[app.Name], d.served[app.Name] = prepared, served[app.Name] != nil
				}
			}
			if reloaded, _ := d.reload(ctx, apps); !reloaded {
				return errUnstarted
			}
		}
		if len(failed) > 0 {
			return errUnstarted
		}
		return nil
	}
}

// reload sends each app's source to its runtime. It reports whether all of them took it, and whether an app may serve
// another contract than before, which one whose page alone changed does not.
func (d *devLoop) reload(ctx context.Context, apps []manifestApp) (reloaded, contracts bool) {
	reloaded = true
	for _, app := range apps {
		if app.Path == "" {
			continue
		}
		page, err := false, errors.New("application removed from the session")
		if i := slices.IndexFunc(d.session.Apps, func(c protocol.App) bool { return c.Name == app.Name }); i >= 0 {
			page, err = d.reloadApp(ctx, app, browserURL("", d.session.Apps[i]))
		}
		contracts = contracts || !page
		if err != nil {
			reason, output := err.Error(), ""
			if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
				reason, output = failure.Message, failure.Output
			}
			d.output.failed(app.Name, reason, output)
			reloaded = false
		}
	}
	return reloaded, contracts
}

// reloadApp sends the source of the app served at mount to its runtime, and reports whether only its page changed.
func (d *devLoop) reloadApp(ctx context.Context, app manifestApp, mount string) (bool, error) {
	defer d.output.measure(app.Name, "reload")()
	directory, err := os.MkdirTemp("", "holon-overlay-")
	if err != nil {
		return false, err
	}
	recorded, cleanup := false, func() { _ = os.RemoveAll(directory) }
	defer func() {
		if !recorded {
			cleanup()
		}
	}()
	root := filepath.Join(directory, "source")
	fp, plan, err := d.writeSource(ctx, app, mount, root)
	if err != nil {
		return false, err
	}
	files, err := digestFiles(ctx, root)
	if err != nil {
		return false, err
	}
	held, seeded := d.sent[app.Name]
	names := maps.Clone(files)
	maps.Copy(names, held.files)
	changed := slices.DeleteFunc(slices.Sorted(maps.Keys(names)), func(name string) bool { return files[name] == held.files[name] })
	if len(changed) == 0 {
		return false, nil
	}
	page := !slices.ContainsFunc(changed, func(name string) bool { return !plan.pageReads(name) })
	runHook := false
	if plan.hook != nil && !page {
		if runHook = d.hooked[app.Name] != fp; runHook {
			plan.Prepare = append(slices.Clone(plan.Prepare), plan.hook)
			if err := writeHolonFile(root, runtimecontract.PlanFile, plan.Plan); err != nil {
				return false, err
			}
		}
		if !slices.Contains(changed, runtimecontract.PlanFile) {
			// The plan held may run the hook where this one does not.
			changed = append(changed, runtimecontract.PlanFile)
		}
	}
	if held.name == "" {
		// An earlier run's source can be this one, which its name tells without the files.
		changed = nil
	}
	working := "building"
	if page {
		working = "updating page"
	}
	d.output.status(app.Name, working, ansi.ProgramStateWorking)
	listed, _ := json.Marshal(files)
	next := heldSource{digest.FromBytes(listed).String(), files}
	started, synced := held.name != "" || seeded && d.served[app.Name], false
	var result protocol.ReloadAppResult
	if started && !plan.buildsPage && d.takesSyncs(ctx, app.Name, root) {
		synced, err = d.sync(ctx, app.Name, root, held.name, next, changed, &result)
	}
	var overlay ocispec.Descriptor
	var packed string
	if err == nil && !synced {
		if overlay, packed, err = packOverlay(ctx, root); err == nil {
			next.name, err = overlay.Digest.String(), d.manager.postOverlay(ctx, d.session.Name, app.Name, "source", packed, &result)
		}
	}
	if err != nil {
		delete(d.sent, app.Name)
		delete(d.hooked, app.Name)
		return false, err
	}
	d.sent[app.Name] = next
	if plan.hook == nil {
		delete(d.hooked, app.Name)
	} else if runHook {
		d.hooked[app.Name] = fp
	}
	_, _ = io.WriteString(d.output.logs(), result.Output)
	recorded = true
	d.record(ctx, app, root, overlay, packed, cleanup)
	return page, nil
}

// writeSource writes the source that the app's runtime is to hold to root. It returns the source's plan, which does not
// run the pre-deploy hook, and a fingerprint of what the hook depends on.
func (d *devLoop) writeSource(ctx context.Context, app manifestApp, mount, root string) (string, devPlan, error) {
	fp, err := snapshotSource(app, root)
	if err != nil {
		return "", devPlan{}, err
	}
	if prepared := d.prepared[app.Name]; prepared != nil {
		if err := prepared.WriteClients(app.Name, root); err != nil {
			return "", devPlan{}, err
		}
		if meta := prepared.Metadata()[app.Name]; meta != nil {
			for _, alias := range slices.Sorted(maps.Keys(meta.Requires)) {
				fp += "\x00" + alias + "=" + meta.Requires[alias]
			}
		}
	}
	entry, err := sourceAppEntry(app, root)
	if err != nil {
		return "", devPlan{}, err
	}
	var page *runtimecontract.Page
	if d.attached && d.served[app.Name] && d.takesSyncs(ctx, app.Name, root) {
		page = pageServer(app.Path, root, mount)
	}
	plan, err := overlayPlan(root, entry, d.served[app.Name], page)
	if err != nil {
		return "", devPlan{}, fmt.Errorf("%s: %w", app.Name, err)
	}
	return fp, plan, writeHolonFile(root, runtimecontract.PlanFile, plan.Plan)
}

// takesSyncs reports whether the platform takes syncs. The first call asks the runtime of app, which must have started.
func (d *devLoop) takesSyncs(ctx context.Context, app, root string) bool {
	if d.syncs == nil {
		// A sync from no source to no source changes nothing, whatever the runtime holds.
		_, err := d.sync(ctx, app, root, "", heldSource{}, nil, nil)
		d.syncs = new(err == nil)
	}
	return *d.syncs
}

// sync sends the app's runtime the changed files of next, the source in root, to apply to the source it calls base. It
// reports whether the runtime then holds next, which it does not if it held another source than these two.
func (d *devLoop) sync(ctx context.Context, app, root, base string, next heldSource, changed []string, result any) (bool, error) {
	header := runtimecontract.Sync{Base: base, Source: next.name}
	entries := []sourceEntry{{name: runtimecontract.SyncFile, path: root + ".sync.json"}}
	for _, name := range changed {
		if next.files[name] == "" {
			header.Removed = append(header.Removed, name)
		} else {
			entries = append(entries, sourceEntry{name: name, path: filepath.Join(root, filepath.FromSlash(name))})
		}
	}
	data, _ := json.Marshal(header)
	if err := os.WriteFile(entries[0].path, data, 0o644); err != nil {
		return false, err
	}
	for i, e := range entries {
		info, err := os.Lstat(e.path)
		if err != nil {
			return false, err
		}
		entries[i].info = info
	}
	_, packed, err := packEntries(ctx, root+".sync.tar.zst", entries)
	if err != nil {
		return false, err
	}
	err = d.manager.postOverlay(ctx, d.session.Name, app, "sync", packed, result)
	if HTTPStatus(err) == http.StatusConflict {
		return false, nil
	}
	return err == nil, err
}

// record uploads the source in root, from which the app starts again if its runtime restarts. A reload has packed it.
func (d *devLoop) record(ctx context.Context, app manifestApp, root string, overlay ocispec.Descriptor, packed string, cleanup func()) {
	if cancel := d.recording[app.Name]; cancel != nil {
		cancel(errSourceSuperseded)
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	d.recording[app.Name] = cancel
	timer := time.AfterFunc(time.Minute, func() { cancel(errSourceUnrecorded) })
	session, upload := d.session.UID, &imageUpload{buildOptions: d.buildOptions, apps: []string{app.Name}}
	d.records.Go(func() {
		defer timer.Stop()
		defer cleanup()
		uploaded := d.output.measure(app.Name, "source upload")
		var err error
		if packed == "" {
			overlay, packed, err = packOverlay(ctx, root)
		}
		var file *os.File
		if err == nil {
			file, err = os.Open(packed)
		}
		if err == nil {
			defer func() { _ = file.Close() }()
			err = upload.repository(ctx, app.Name, func(repository *remote.Repository, _ protocol.UploadGrant) error {
				if _, err := file.Seek(0, io.SeekStart); err != nil {
					return err
				}
				if err := repository.Blobs().Push(ctx, overlay, file); err != nil {
					return err
				}
				manifest, err := oras.PackManifest(ctx, repository, oras.PackManifestVersion1_1, runtimecontract.OverlayMediaType,
					oras.PackManifestOptions{Layers: []ocispec.Descriptor{overlay}})
				if err != nil {
					return err
				}
				return repository.Tag(ctx, manifest, session)
			})
		}
		uploaded()
		if cause := cmp.Or(context.Cause(ctx), err); err != nil && cause != errSourceSuperseded {
			d.output.mu.Lock()
			if d.output.rows[app.Name].state != ansi.ProgramStateError {
				d.output.setLocked(app.Name, fmt.Sprintf("serves this save, but a restart loses it: %v", cause), ansi.ProgramStateError, "")
			}
			d.output.mu.Unlock()
		}
	})
}

func writeHolonFile(root, name string, value any) error {
	data, _ := json.Marshal(value)
	target := filepath.Join(root, filepath.FromSlash(name))
	return errors.Join(os.MkdirAll(filepath.Dir(target), 0o755), os.WriteFile(target, data, 0o644))
}

// sourceEntry is a file, link or directory of a source, at the slash-separated path name there and at path here.
type sourceEntry struct {
	name, path string
	info       fs.FileInfo
}

// listSource lists the source that roots make together, in the order of its paths. The first root with a path provides it.
func listSource(excluded []string, roots ...string) ([]sourceEntry, error) {
	matcher, err := patternmatcher.New(excluded)
	if err != nil {
		return nil, err
	}
	entries := map[string]sourceEntry{}
	for _, root := range roots {
		if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if rel = filepath.ToSlash(rel); rel == "." || entries[rel].info != nil {
				return nil
			}
			if skip, err := matcher.MatchesOrParentMatches(rel); err != nil || skip {
				return err
			}
			info, err := d.Info()
			if err == nil {
				entries[rel] = sourceEntry{rel, p, info}
			}
			return err
		}); err != nil {
			return nil, err
		}
	}
	return slices.SortedFunc(maps.Values(entries), func(a, b sourceEntry) int { return strings.Compare(a.name, b.name) }), nil
}

// digestFiles digests each file and link of the source in root, by its path, but for those that only type checks read.
func digestFiles(ctx context.Context, root string) (map[string]string, error) {
	entries, err := listSource(typegen.TypeOnly, root)
	if err != nil {
		return nil, err
	}
	files := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.info.IsDir() {
			continue
		}
		digester := digest.SHA256.Digester()
		if err := writeStableTar(ctx, digester.Hash(), []sourceEntry{e}); err != nil {
			return nil, err
		}
		files[e.name] = digester.Digest().String()
	}
	return files, nil
}

func writeStableTar(ctx context.Context, w io.Writer, entries []sourceEntry) error {
	tw := tar.NewWriter(w)
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		link := ""
		if e.info.Mode()&os.ModeSymlink != 0 {
			var err error
			if link, err = os.Readlink(e.path); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(e.info, link)
		if err != nil {
			return err
		}
		owner := e.info.Mode().Perm() & 0o700
		hdr.Name, hdr.Mode, hdr.ModTime = e.name, int64(owner|owner>>3&0o050|owner>>6&0o005), time.Unix(0, 0)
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

func packOverlay(ctx context.Context, roots ...string) (ocispec.Descriptor, string, error) {
	entries, err := listSource(nil, roots...)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	return packEntries(ctx, roots[0]+".tar.zst", entries)
}

func packEntries(ctx context.Context, name string, entries []sourceEntry) (ocispec.Descriptor, string, error) {
	file, err := os.Create(name)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	defer func() { _ = file.Close() }()
	digester := digest.SHA256.Digester()
	compressed, err := zstd.NewWriter(io.MultiWriter(file, digester.Hash()), zstd.WithEncoderConcurrency(1))
	if err == nil {
		err = errors.Join(writeStableTar(ctx, compressed, entries), compressed.Close())
	}
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	overlay := ocispec.Descriptor{MediaType: runtimecontract.OverlayMediaType, Digest: digester.Digest()}
	overlay.Size, err = file.Seek(0, io.SeekCurrent)
	return overlay, name, err
}

func (m *Client) postOverlay(ctx context.Context, session, app, route, overlay string, result any) error {
	file, err := os.Open(overlay)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	token, err := m.bearerToken(ctx, "")
	if err != nil {
		return err
	}
	return m.sendJSON(ctx, apiRequest{
		Host:        protocol.DevHost,
		Path:        path.Join(protocol.APIPathSessions, session, "apps", app, route),
		Token:       token,
		Body:        file,
		ContentType: runtimecontract.OverlayMediaType,
	}, result)
}

// pageServer returns how to serve the page of the source in root at mount from its development server, or nil if the
// holon-ui installed for the app in dir has none, or if it is not holon-ui that builds the page.
func pageServer(dir, root, mount string) *runtimecontract.Page {
	const command = "holon-ui-dev"
	var installed struct {
		Bin map[string]string `json:"bin"`
	}
	data, err := os.ReadFile(typegen.InstalledPackage(dir, typegen.NodePackages[typegen.TargetUI]))
	if err != nil || json.Unmarshal(data, &installed) != nil || installed.Bin[command] == "" {
		return nil
	}
	configs, _ := fs.Glob(os.DirFS(root), "vite.config.*")
	if !slices.ContainsFunc(configs, func(name string) bool {
		config, _ := os.ReadFile(filepath.Join(root, name))
		return bytes.Contains(config, []byte("holon-ui/vite"))
	}) {
		return nil
	}
	return &runtimecontract.Page{
		Serve: []string{"node_modules/.bin/" + command}, Mount: mount, Paths: append([]string{"ui", typegen.PageClient}, configs...),
	}
}

// overlayPlan plans how the source in root runs. Its page comes from the server given, or else is built if it is to have one.
func overlayPlan(root, entry string, page bool, server *runtimecontract.Page) (devPlan, error) {
	source := os.DirFS(root)
	steps, err := recipe.Read(source, entry)
	if err != nil {
		return devPlan{}, err
	}
	inputs := digest.SHA256.Digester()
	for _, name := range steps.Inputs {
		data, err := fs.ReadFile(source, name)
		if err != nil {
			return devPlan{}, err
		}
		_, _ = fmt.Fprintf(inputs.Hash(), "%s\x00%d\x00", name, len(data))
		_, _ = inputs.Hash().Write(data)
	}
	plan := devPlan{hook: steps.PreDeploy, Plan: runtimecontract.Plan{
		Install: runtimecontract.Install{Inputs: inputs.Digest().String(), Commands: steps.Install},
		Prepare: steps.Compile,
		Start:   steps.Start,
	}}
	if page && server == nil {
		plan.Prepare, plan.buildsPage = slices.Concat(steps.Build, steps.Compile), len(steps.Build) > 0
	} else if len(steps.Build) > 0 {
		if plan.Page = server; len(steps.Compile) > 0 {
			err = stubEmbeds(root, root)
		}
	}
	return plan, err
}
