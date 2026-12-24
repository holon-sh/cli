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
	watcher              fileWatcher
	metadata, discovered map[string]bool
	contexts             map[string][]string
	discoverDir          string
	changes              chan devChange
	output               *progressOutput
	done                 chan struct{}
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
		metadata[canonicalFile(manifest.file)] = true
	}
	if !manifest.explicitFile {
		dirs := slices.Concat([]string{manifest.baseDir, manifest.startDir}, manifest.watchManifestDirs)
		if manifest.startDir != "" {
			start, err := canonicalDir(manifest.startDir)
			if err != nil {
				start = filepath.Clean(manifest.startDir)
			}
			if checkout := typegen.CheckoutRoot(start); checkout != "" && checkout != start {
				for cur := filepath.Dir(start); cur != ""; cur = filepath.Dir(cur) {
					dirs = append(dirs, cur)
					if cur == checkout || cur == filepath.Dir(cur) {
						break
					}
				}
			}
		}
		for _, dir := range dirs {
			if dir == "" {
				continue
			}
			canon, err := canonicalDir(dir)
			if err != nil {
				canon = filepath.Clean(dir)
			}
			metadata[filepath.Join(canon, "holon.yaml")] = true
			metadata[filepath.Join(canon, "holon.yml")] = true
		}
	}
	discoverDir := ""
	if manifest.discoverDir != "" {
		if canon, err := canonicalDir(manifest.discoverDir); err == nil {
			discoverDir = canon
		} else {
			discoverDir = filepath.Clean(manifest.discoverDir)
		}
	}
	w := &devWatcher{
		watcher: watcher, metadata: metadata, contexts: map[string][]string{}, discovered: map[string]bool{}, discoverDir: discoverDir,
		changes: make(chan devChange), output: output, done: make(chan struct{}),
	}
	for _, app := range manifest.discovered {
		if app.Path != "" {
			if canon, err := canonicalDir(app.Path); err == nil {
				w.discovered[canon] = true
			} else {
				w.discovered[filepath.Clean(app.Path)] = true
			}
		}
	}
	for _, app := range manifest.Apps {
		if app.Descriptor != "" {
			w.metadata[canonicalFile(app.Descriptor)] = true
		}
		if app.Path == "" {
			continue
		}
		canonPath, err := canonicalDir(app.Path)
		if err != nil {
			canonPath = filepath.Clean(app.Path)
		}
		w.discovered[canonPath] = true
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
		if err = watcher.Add(w.discoverDir); err != nil {
			return nil, fmt.Errorf("watch discovery directory: %w", err)
		}
		if err = w.watchDiscoveryChildren(); err != nil {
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

func (w *devWatcher) watchDiscoveryChildren() error {
	entries, err := os.ReadDir(w.discoverDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "node_modules" || !entry.IsDir() || !protocol.ValidAppName(name) {
			continue
		}
		if err := w.watcher.Add(filepath.Join(w.discoverDir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (w *devWatcher) isDiscoveryChange(p string, op fsnotify.Op) bool {
	if w.discoverDir == "" {
		return false
	}
	if filepath.Dir(p) == w.discoverDir {
		if base := filepath.Base(p); base == "holon.yaml" || base == "holon.yml" {
			return true
		}
	}
	rootDesc := filepath.Join(w.discoverDir, "server.json")
	if p == rootDesc {
		_ = w.watchDiscoveryChildren()
		return true
	}
	rootInfo, rootErr := os.Lstat(rootDesc)
	hasRootDesc := rootErr == nil && !rootInfo.IsDir()
	if filepath.Dir(p) == w.discoverDir {
		name := filepath.Base(p)
		if strings.HasPrefix(name, ".") || name == "node_modules" || !protocol.ValidAppName(name) {
			return false
		}
		if info, err := os.Lstat(p); err == nil {
			if !info.IsDir() {
				return false
			}
			_ = w.watcher.Add(p)
			if hasRootDesc {
				return false
			}
			if desc, err := os.Lstat(filepath.Join(p, "server.json")); err == nil && desc.Mode().IsRegular() {
				w.discovered[p] = true
				return true
			}
			return false
		}
		if hasRootDesc {
			return false
		}
		return op.Has(fsnotify.Remove|fsnotify.Rename) && w.discovered[p]
	}
	if !hasRootDesc && filepath.Base(p) == "server.json" && filepath.Dir(filepath.Dir(p)) == w.discoverDir {
		name := filepath.Base(filepath.Dir(p))
		if !strings.HasPrefix(name, ".") && name != "node_modules" && protocol.ValidAppName(name) {
			w.discovered[filepath.Dir(p)] = true
			return true
		}
	}
	return false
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
			discoveryChange := w.isDiscoveryChange(p, event.Op)
			pending.manifest = pending.manifest || w.metadata[p] || discoveryChange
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
	recordPath         string
	started            time.Time
	session            protocol.SessionResponse
	unapplied, rollout bool
	sent, hooked       map[string]string
	recording          map[string]context.CancelCauseFunc
	records            sync.WaitGroup
	prepared           map[string]*typegen.Prepared
	served             map[string]bool
	unlock             func()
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
	if len(change.contexts) != 0 && d.reload(ctx, d.filterApps(func(app manifestApp) bool { return !change.contexts[app.Path] })) && !d.rollout {
		d.regenerate(ctx)
	}
	if !d.rollout {
		d.output.finishApps(true)
	}
	return rewatch
}

func (d *devLoop) syncSessionRecord() {
	if d.session.Name == "" || d.recordPath == "" {
		return
	}
	next := d.manager.sessionRecordPath(d.manifest, d.apps)
	if next != d.recordPath {
		d.recordPath = next
		_ = writePrivateFile(d.recordPath, true, []byte(d.session.Name))
	}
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

func appendUniqueDir(dirs []string, dir string) []string {
	if dir == "" {
		return dirs
	}
	if canon, err := canonicalDir(dir); err == nil {
		dir = canon
	} else {
		dir = filepath.Clean(dir)
	}
	if slices.Contains(dirs, dir) {
		return dirs
	}
	return append(dirs, dir)
}

func (d *devLoop) apply(ctx context.Context) (bool, bool, error) {
	var manifest manifestSpec
	var err error
	if d.manifest.explicitFile {
		manifest, err = resolveManifestFile(d.manifest.file)
	} else {
		manifest, err = resolveManifestFileIn("", cmp.Or(d.manifest.startDir, d.manifest.baseDir))
	}
	if err != nil {
		return false, false, err
	}
	if err := d.checkOrigin(manifest); err != nil {
		return false, false, err
	}
	manifest.explicitFile = d.manifest.explicitFile
	manifest.implicitApps = d.manifest.implicitApps
	manifest.sources = d.manifest.sources
	watchDirs := slices.Clone(d.manifest.watchManifestDirs)
	if !manifest.explicitFile {
		watchDirs = appendUniqueDir(watchDirs, d.manifest.baseDir)
		watchDirs = appendUniqueDir(watchDirs, manifest.baseDir)
	}
	manifest.watchManifestDirs = watchDirs
	apps := d.apps
	if manifest.implicitApps {
		if manifest.defaultApp != "" {
			apps = []string{manifest.defaultApp}
		} else {
			apps = nil
		}
	}
	if len(manifest.Apps) == 0 {
		needDiscovery := len(apps) == 0 || slices.ContainsFunc(apps, func(name string) bool {
			return !slices.ContainsFunc(manifest.sources, func(s manifestApp) bool { return s.Name == name })
		})
		discovered, dErr := discoverManifestApps(manifest.baseDir)
		if dErr != nil {
			if needDiscovery {
				return false, false, dErr
			}
		} else {
			manifest.discovered = discovered
		}
		if len(apps) == 0 && len(manifest.discovered) == 0 && len(manifest.sources) == 0 {
			return false, false, errors.New("no apps declared and no server.json or ./*/server.json found")
		}
	}
	resolved, err := resolveManifest(ctx, d.buildOptions, manifest, d.session.Apps, apps...)
	if err != nil {
		return false, false, err
	}
	if reflect.DeepEqual(resolved.Apps, d.manifest.Apps) {
		rewatch := resolved.file != d.manifest.file || resolved.baseDir != d.manifest.baseDir || resolved.discoverDir != d.manifest.discoverDir
		if rewatch || resolved.defaultApp != d.manifest.defaultApp || resolved.Origin != d.manifest.Origin || !slices.Equal(apps, d.apps) {
			d.manifest = resolved
			d.apps = apps
			d.syncSessionRecord()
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
	d.syncSessionRecord()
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
	maps.DeleteFunc(d.sent, func(_, sent string) bool { return sent == "" })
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
				} else if sent != "" {
					return fmt.Errorf("%s: %w", app.Name, err)
				}
			}
			if app.Path != "" && d.sent[app.Name] == "" {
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
				prepared, err := prepareContracts(ctx, []manifestApp{app}, d.session.Apps, d.buildOptions, devContractTarget{session: d.session.Name, served: served})
				if err != nil {
					if d.clearSeeded() {
						return d.generate(ctx)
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
			prepared, err := prepareContracts(ctx, apps, d.session.Apps, d.buildOptions, devContractTarget{session: d.session.Name, served: served})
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
	directory, err := os.MkdirTemp("", "holon-overlay-")
	if err != nil {
		return err
	}
	cleanup, root := func() { _ = os.RemoveAll(directory) }, filepath.Join(directory, "source")
	var fp string
	if fp, err = snapshotSource(app, root); err == nil {
		if prepared := d.prepared[app.Name]; prepared != nil {
			err = prepared.WriteClients(app.Name, root)
			if meta := prepared.Metadata()[app.Name]; meta != nil {
				for _, alias := range slices.Sorted(maps.Keys(meta.Requires)) {
					fp += "\x00" + alias + "=" + meta.Requires[alias]
				}
			}
		}
	}
	var entry string
	if err == nil {
		entry, err = sourceAppEntry(app, root)
	}
	var plan runtimecontract.Plan
	var hook []string
	if err == nil {
		if plan, hook, err = overlayPlan(root, entry, d.served[app.Name]); err != nil {
			err = fmt.Errorf("%s: %w", app.Name, err)
		}
	}
	digester := digest.SHA256.Digester()
	if err == nil {
		if err = writeHolonFile(root, runtimecontract.PlanFile, plan); err == nil {
			err = writeStableTar(ctx, digester.Hash(), typegen.TypeOnly, root)
		}
	}
	if err == nil && digester.Digest().String() != d.sent[app.Name] {
		runHook := hook != nil && d.hooked[app.Name] != fp
		if runHook {
			plan.Prepare = append(slices.Clone(plan.Prepare), hook)
			err = writeHolonFile(root, runtimecontract.PlanFile, plan)
		}
		d.output.status(app.Name, "building", ansi.ProgramStateWorking)
		var overlay ocispec.Descriptor
		var file string
		var result protocol.ReloadAppResult
		if err == nil {
			if overlay, file, err = packOverlay(ctx, root); err == nil {
				err = d.manager.postOverlay(ctx, d.session.Name, app.Name, "source", file, &result)
			}
		}
		if err == nil {
			d.sent[app.Name] = digester.Digest().String()
			if hook == nil {
				delete(d.hooked, app.Name)
			} else if runHook {
				d.hooked[app.Name] = fp
			}
			_, _ = io.WriteString(d.output.logs(), result.Output)
			d.record(ctx, app, overlay, file, cleanup)
			return nil
		}
		delete(d.sent, app.Name)
		delete(d.hooked, app.Name)
	}
	cleanup()
	return err
}

func (d *devLoop) record(ctx context.Context, app manifestApp, overlay ocispec.Descriptor, name string, cleanup func()) {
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
		file, err := os.Open(name)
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

func writeStableTar(ctx context.Context, w io.Writer, excluded []string, roots ...string) error {
	matcher, err := patternmatcher.New(excluded)
	if err != nil {
		return err
	}
	type entry struct {
		path string
		info fs.FileInfo
	}
	entries := map[string]entry{}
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
				entries[rel] = entry{p, info}
			}
			return err
		}); err != nil {
			return err
		}
	}
	tw := tar.NewWriter(w)
	for _, rel := range slices.Sorted(maps.Keys(entries)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		e, link := entries[rel], ""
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
		hdr.Name, hdr.Mode, hdr.ModTime = rel, int64(owner|owner>>3&0o050|owner>>6&0o005), time.Unix(0, 0)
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
	name := roots[0] + ".tar.zst"
	file, err := os.Create(name)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	defer func() { _ = file.Close() }()
	digester := digest.SHA256.Digester()
	compressed, err := zstd.NewWriter(io.MultiWriter(file, digester.Hash()), zstd.WithEncoderConcurrency(1))
	if err == nil {
		err = errors.Join(writeStableTar(ctx, compressed, nil, roots...), compressed.Close())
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

func overlayPlan(root, entry string, page bool) (runtimecontract.Plan, []string, error) {
	source := os.DirFS(root)
	steps, err := recipe.Read(source)
	if err != nil {
		return runtimecontract.Plan{}, nil, err
	}
	inputs := digest.SHA256.Digester()
	for _, name := range steps.Inputs {
		data, err := fs.ReadFile(source, name)
		if err != nil {
			return runtimecontract.Plan{}, nil, err
		}
		_, _ = fmt.Fprintf(inputs.Hash(), "%s\x00%d\x00", name, len(data))
		_, _ = inputs.Hash().Write(data)
	}
	plan := runtimecontract.Plan{Install: runtimecontract.Install{Inputs: inputs.Digest().String(), Commands: steps.Install}, Start: slices.Concat(steps.Serve, []string{entry})}
	if page {
		plan.Prepare = steps.Build
	}
	return plan, steps.PreDeploy, nil
}
