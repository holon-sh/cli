package installation

import (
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
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/fsnotify/fsnotify"
	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/tonistiigi/fsutil"
	fstypes "github.com/tonistiigi/fsutil/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry/remote"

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
	contexts sets.Set[string]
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
	watcher            fileWatcher
	metadata, contexts sets.Set[string]
	changes            chan devChange
	output             *progressOutput
	done               chan struct{}
	clock              clock.WithTicker
}

func newDevWatcher(manifest manifestSpec, watch func() (fileWatcher, error), clk clock.WithTicker, output *progressOutput) (*devWatcher, error) {
	watcher, err := watch()
	if err != nil {
		return nil, err
	}
	w := &devWatcher{
		watcher: watcher, metadata: sets.New(manifest.file), contexts: sets.New[string](),
		changes: make(chan devChange), output: output, done: make(chan struct{}), clock: clk,
	}
	for _, app := range manifest.Apps {
		if app.Descriptor != "" {
			w.metadata.Insert(app.Descriptor)
		}
		if app.Path == "" {
			continue
		}
		w.metadata.Insert(filepath.Join(app.Path, "server.json"))
		w.contexts.Insert(app.Path)
		rules, err := typegen.ReadSourceRules(app.Path)
		if err == nil {
			err = w.watchTree(rules, app.Path)
		}
		if err != nil {
			_ = watcher.Close()
			return nil, err
		}
	}
	for p := range w.metadata {
		if err := watcher.Add(filepath.Dir(p)); err != nil {
			_ = watcher.Close()
			return nil, fmt.Errorf("watch descriptor or manifest: %w", err)
		}
	}
	go w.run()
	return w, nil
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

func (w *devWatcher) observe(root, p string, op fsnotify.Op) (bool, error) {
	rules, err := typegen.ReadSourceRules(root)
	if err != nil {
		return false, err
	}
	info, statErr := os.Stat(p)
	dir := statErr == nil && info.IsDir()
	ignored, below, err := rules.Ignored(p, dir)
	if err != nil {
		return false, err
	}
	if slices.Contains([]string{dockerignoreFile, ".gitignore", ".gitmodules", ".git"}, filepath.Base(p)) {
		return true, w.watchTree(rules, filepath.Dir(p))
	}
	if dir && !below && op.Has(fsnotify.Create) {
		err = w.watchTree(rules, p)
	}
	return !ignored, err
}

func (w *devWatcher) run() {
	defer close(w.done)
	pending := devChange{contexts: sets.New[string]()}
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
			p := filepath.Clean(event.Name)
			if slices.ContainsFunc(editorPatterns, func(pat string) bool { m, _ := filepath.Match(pat, filepath.Base(p)); return m }) {
				continue
			}
			if w.metadata.Has(p) {
				pending.manifest = true
			}
			for root := range w.contexts {
				if rel, _ := filepath.Rel(root, p); !filepath.IsLocal(rel) {
					continue
				}
				changed, err := w.observe(root, p, event.Op)
				if changed {
					pending.contexts.Insert(root)
				}
				w.output.problem("file watcher", err)
			}
			debounce = w.clock.After(devDebounce)
		case <-debounce:
			if pending.contexts.Len() != 0 || pending.manifest {
				output = w.changes
			}
		case output <- pending:
			pending, output = devChange{contexts: sets.New[string]()}, nil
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
	manifest           manifestSpec
	apps               []string
	clock              clock.WithTickerAndDelayedExecution
	watch              func() (fileWatcher, error)
	started            time.Time
	options            buildOptions
	session            protocol.SessionResponse
	updating           sets.Set[string]
	unapplied, rollout bool
	sent               map[string]string
	recording          map[string]context.CancelCauseFunc
	records            sync.WaitGroup
	accepted           map[string]*preparedTypes
	unlock             func()
}

type sessionRead struct {
	session protocol.SessionResponse
	err     error
}

type packedSource struct {
	overlay    ocispec.Descriptor
	key        digest.Digest
	root, file string
	upload     *imageUpload
}

func (d *devLoop) filterApps(drop func(manifestApp) bool) []manifestApp {
	return slices.DeleteFunc(slices.Clone(d.manifest.Apps), drop)
}

func (d *devLoop) run(ctx context.Context, stdout io.Writer) error {
	watcher, err := newDevWatcher(d.manifest, d.watch, d.clock, d.options.output)
	if err != nil {
		return fmt.Errorf("watch build contexts: %w", err)
	}
	defer func() { _ = watcher.Close() }()
	ctx, cancel := context.WithCancel(ctx)
	var background sync.WaitGroup
	session := d.session.Name
	background.Go(func() {
		ticker := d.clock.NewTicker(renewalInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C():
				_ = d.options.manager.Call(ctx, protocol.DevHost, protocol.ToolRenewSession, protocol.SessionRequest{Session: session}, nil)
			}
		}
	})
	if d.options.output.verbose {
		background.Go(func() {
			input := protocol.SessionLogsRequest{Since: d.started.Format(time.RFC3339Nano)}
			input.Session = session
			if err := d.options.manager.StreamLogs(ctx, input, stdout); ctx.Err() == nil {
				d.options.output.problem("log stream", fmt.Errorf("stopped: %w", err))
			}
		})
	}
	defer func() { cancel(); background.Wait() }()
	for ctx.Err() == nil {
		if err := d.options.manager.authorizeOperation(ctx, d.session); err != nil {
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
				d.finish()
				if started {
					if err := d.options.output.endpoints(stdout, "Ready", d.options.manager, d.session.Name, d.manifest.Apps, false); err != nil {
						return err
					}
				}
			}
		}
		reportSessionProgress(d.session, d.options.output, d.rollout)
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
				next, err := newDevWatcher(d.manifest, d.watch, d.clock, d.options.output)
				if err != nil {
					return fmt.Errorf("watch build contexts: %w", err)
				}
				_ = watcher.Close()
				watcher = next
			}
		}
	}
	return nil
}

func (d *devLoop) readSession(ctx context.Context) (<-chan sessionRead, context.CancelFunc) {
	ctx, stop := context.WithCancel(ctx)
	name, revision, result := d.session.Name, d.session.Revision, make(chan sessionRead, 1)
	go func() {
		session, err := d.options.manager.awaitSession(ctx, name, revision)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-d.clock.After(workflowPoll):
			}
		}
		result <- sessionRead{session, err}
	}()
	return result, stop
}

func (d *devLoop) poll(current protocol.SessionResponse, err error) error {
	if expiry, err := time.Parse(time.RFC3339Nano, d.session.ExpiresAt); err == nil && !expiry.After(d.clock.Now()) {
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
		d.options.output.problem("remote deployment", nil)
	}
	if !terminalCondition(condition) {
		return nil
	}
	message := "remote session unavailable"
	if current.Condition(protocol.ConditionAvailable).Status == protocol.ConditionTrue {
		message = "remote update failed; existing service remains available"
	}
	d.options.output.problem("remote deployment",
		fmt.Errorf("%s (generation %d): %s: %s", message, current.Generation, condition.Reason, condition.Message))
	d.rollout = false
	for _, app := range sets.List(d.updating) {
		d.fail(app, "", "")
	}
	return nil
}

func (d *devLoop) begin(app string) {
	d.updating.Insert(app)
	d.options.output.status(app, "building", tea.ProgramStateWorking)
}
func (d *devLoop) fail(app, reason, output string) {
	d.updating.Delete(app)
	d.options.output.failed(app, reason, output)
}
func (d *devLoop) finish() {
	for _, app := range sets.List(d.updating) {
		d.options.output.ready(app)
	}
	d.updating.Clear()
}

func (d *devLoop) rebuild(ctx context.Context, change devChange) bool {
	if change.manifest || d.unapplied {
		applied, err := d.apply(ctx)
		if ctx.Err() != nil {
			return false
		}
		d.unapplied = err != nil
		d.options.output.problem("manifest", err)
		if applied {
			return true
		}
	}
	if change.contexts.Len() != 0 && d.reload(ctx, d.filterApps(func(app manifestApp) bool { return !change.contexts.Has(app.Path) })) && !d.rollout {
		d.regenerate(ctx)
	}
	if !d.rollout {
		d.finish()
	}
	return false
}

func (d *devLoop) apply(ctx context.Context) (bool, error) {
	manifest, err := resolveManifestFile(d.manifest.file)
	if err != nil {
		return false, err
	}
	manifest.sources, manifest.deployed = d.manifest.sources, appsByName(d.session.Apps)
	resolved, err := resolveManifest(ctx, d.options, manifest, d.apps...)
	if err != nil || reflect.DeepEqual(resolved.Apps, d.manifest.Apps) {
		return false, err
	}
	d.options.output.headline(deployingApps, tea.ProgramStateWorking)
	d.unlock()
	if d.unlock, err = lockSources(resolved); err != nil {
		d.unlock = func() {}
		return false, err
	}
	request, err := uploadManifest(ctx, resolved, d.options)
	if err == nil {
		err = d.update(ctx, request)
	}
	if err != nil {
		return false, err
	}
	d.manifest = resolved
	return true, nil
}

func (d *devLoop) update(ctx context.Context, desired protocol.AppsRequest) error {
	var remove []string
	for _, app := range d.session.Apps {
		if !app.Inherited && !slices.ContainsFunc(desired.Apps, func(k protocol.App) bool { return k.Name == app.Name }) {
			remove = append(remove, app.Name)
		}
	}
	updated, err := replaceExecution(ctx, d.options.manager, d.session.Name, d.session, desired, remove...)
	if err != nil {
		return err
	}
	for _, app := range desired.Apps {
		d.begin(app.Name)
	}
	for _, name := range remove {
		d.options.output.status(name, "removed", tea.ProgramStateDone)
	}
	d.session, d.rollout = updated, true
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
	d.options.output.problem("MCP types", err)
	return true
}

func (d *devLoop) generate(ctx context.Context) error {
	if !d.reload(ctx, d.filterApps(func(app manifestApp) bool {
		_, running := d.sent[app.Name]
		return running || len(app.resolved.Requires) != 0
	})) {
		return errUnstarted
	}
	d.options.session = d.session.Name
	for {
		served := map[string]*typegen.Served{}
		for _, app := range d.manifest.Apps {
			sent, running := d.sent[app.Name]
			if !running {
				continue
			}
			if answer, err := d.options.manager.appContract(ctx, d.session.Name, app.Name); err == nil {
				served[app.Name] = answer
			} else if sent != "" {
				return fmt.Errorf("%s: %w", app.Name, err)
			}
		}
		pending := sets.New[string]()
		for _, app := range d.manifest.Apps {
			if app.Path != "" && d.sent[app.Name] == "" {
				pending.Insert(app.Name)
			}
		}
		manifest, last := d.manifest, len(pending) == 0
		if !last {
			manifest.Apps = d.filterApps(func(app manifestApp) bool { return pending.HasAny(app.resolved.Requires...) })
		}
		prepared, _, err := prepareManifestTypes(ctx, manifest, d.options, served)
		if err != nil {
			seeded := len(d.sent)
			maps.DeleteFunc(d.sent, func(_, sent string) bool { return sent == "" })
			if len(d.sent) != seeded {
				return d.generate(ctx)
			}
			return err
		}
		for _, app := range prepared.Apps {
			if p := app.resolved.types; p != nil {
				d.accepted[app.Name] = p
			}
		}
		if !d.reload(ctx, manifest.Apps) {
			return errUnstarted
		}
		if last {
			return nil
		}
	}
}

func (d *devLoop) reload(ctx context.Context, apps []manifestApp) bool {
	reloaded := true
	for _, app := range apps {
		if app.Path == "" {
			continue
		}
		removed := !slices.ContainsFunc(d.session.Apps, func(c protocol.App) bool { return c.Name == app.Name })
		if err := d.reloadApp(ctx, app, removed); err != nil {
			reason, output := err.Error(), ""
			if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
				reason, output = failure.Message, failure.Output
			}
			d.fail(app.Name, reason, output)
			reloaded = false
		}
	}
	return reloaded
}

func (d *devLoop) pack(ctx context.Context, app manifestApp) (_ packedSource, cleanup func(), err error) {
	directory, err := os.MkdirTemp("", "holon-overlay-")
	if err != nil {
		return packedSource{}, func() {}, err
	}
	cleanup, root := func() { _ = os.RemoveAll(directory) }, filepath.Join(directory, "source")
	if _, err = snapshotSource(app, root); err != nil {
		return packedSource{}, cleanup, err
	}
	accepted := d.accepted[app.Name]
	if accepted != nil {
		if err = accepted.prepared.WriteClients(app.Name, root); err != nil {
			return packedSource{}, cleanup, err
		}
	}
	entry, err := sourceAppEntry(app, root)
	var plan runtimecontract.Plan
	if err == nil {
		if plan, err = overlayPlan(root, entry, accepted != nil && !accepted.unserved); err != nil {
			err = fmt.Errorf("%s: %w", app.Name, err)
		}
	}
	var read fsutil.FS
	if err == nil {
		err = writeHolonFile(root, runtimecontract.PlanFile, plan)
	}
	if err == nil {
		read, err = stableSource(root, typegen.TypeOnly)
	}
	if err != nil {
		return packedSource{}, cleanup, err
	}
	digester := digest.SHA256.Digester()
	err = fsutil.WriteTar(ctx, read, digester.Hash())
	return packedSource{key: digester.Digest(), root: root, upload: &imageUpload{buildOptions: d.options, manifest: manifestSpec{Apps: []manifestApp{app}}}}, cleanup, err
}

func (d *devLoop) reloadApp(ctx context.Context, app manifestApp, removed bool) error {
	defer d.options.output.measure(app.Name, "reload")()
	if removed {
		return errors.New("application removed from the session")
	}
	packed, cleanup, err := d.pack(ctx, app)
	if err == nil && packed.key.String() != d.sent[app.Name] {
		d.begin(app.Name)
		var result protocol.ReloadAppResult
		if packed.overlay, packed.file, err = packOverlay(ctx, packed.root); err == nil {
			err = d.options.manager.postOverlay(ctx, d.session.Name, app.Name, "source", packed.file, &result)
		}
		if err == nil {
			d.sent[app.Name] = packed.key.String()
			_, _ = io.WriteString(d.options.output.logs(), result.Output)
			d.record(ctx, app.Name, packed, cleanup)
			return nil
		}
		delete(d.sent, app.Name)
	}
	cleanup()
	return err
}

func (d *devLoop) record(ctx context.Context, app string, packed packedSource, cleanup func()) {
	if cancel := d.recording[app]; cancel != nil {
		cancel(errSourceSuperseded)
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	d.recording[app] = cancel
	d.clock.AfterFunc(time.Minute, func() { cancel(errSourceUnrecorded) })
	session := d.session.UID
	d.records.Go(func() {
		defer cleanup()
		uploaded := d.options.output.measure(app, "source upload")
		file, err := os.Open(packed.file)
		if err == nil {
			defer func() { _ = file.Close() }()
			err = packed.upload.repository(ctx, app, func(repository *remote.Repository, _ protocol.UploadGrant) error {
				if _, err := file.Seek(0, io.SeekStart); err != nil {
					return err
				}
				if err := repository.Blobs().Push(ctx, packed.overlay, file); err != nil {
					return err
				}
				manifest, err := oras.PackManifest(ctx, repository, oras.PackManifestVersion1_1, runtimecontract.OverlayMediaType,
					oras.PackManifestOptions{Layers: []ocispec.Descriptor{packed.overlay}})
				if err != nil {
					return err
				}
				return repository.Tag(ctx, manifest, session)
			})
		}
		uploaded()
		if cause := cmp.Or(context.Cause(ctx), err); err != nil && cause != errSourceSuperseded {
			d.options.output.unrecorded(app, cause)
		}
	})
}

func stableSource(root string, excluded []string) (fsutil.FS, error) {
	source, err := fsutil.NewFS(root)
	if err != nil {
		return nil, err
	}
	return fsutil.NewFilterFS(source, &fsutil.FilterOpt{
		Map: func(_ string, s *fstypes.Stat) fsutil.MapResult {
			owner := s.Mode & 0o700
			s.Mode = s.Mode&^0o777 | owner | owner>>3&0o050 | owner>>6&0o005
			s.ModTime, s.Uid, s.Gid, s.Xattrs = 0, 0, 0, nil
			return fsutil.MapResultKeep
		},
		ExcludePatterns: excluded,
	})
}

func writeHolonFile(root, name string, value any) error {
	data, _ := json.Marshal(value)
	return writeSourceFile(root, name, data)
}

func writeSourceFile(root, name string, data []byte) error {
	target := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0o644)
}

func packOverlay(ctx context.Context, roots ...string) (ocispec.Descriptor, string, error) {
	var stable fsutil.FS
	for _, root := range slices.Backward(roots) {
		layer, err := stableSource(root, nil)
		if err != nil {
			return ocispec.Descriptor{}, "", err
		}
		if stable != nil {
			layer = overlayFS{upper: layer, lower: stable}
		}
		stable = layer
	}
	name := roots[0] + ".tar.zst"
	file, err := os.Create(name)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	defer func() { _ = file.Close() }()
	digester := digest.SHA256.Digester()
	compressed, err := zstd.NewWriter(io.MultiWriter(file, digester.Hash()), zstd.WithEncoderConcurrency(1))
	if err == nil {
		err = errors.Join(fsutil.WriteTar(ctx, stable, compressed), compressed.Close())
	}
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	overlay := ocispec.Descriptor{MediaType: runtimecontract.OverlayMediaType, Digest: digester.Digest()}
	overlay.Size, err = file.Seek(0, io.SeekCurrent)
	return overlay, name, err
}

type overlayFS struct{ upper, lower fsutil.FS }

func (o overlayFS) Walk(ctx context.Context, target string, fn fs.WalkDirFunc) error {
	upper := sets.New[string]()
	if err := o.upper.Walk(ctx, target, func(p string, entry fs.DirEntry, err error) error {
		upper.Insert(p)
		return fn(p, entry, err)
	}); err != nil {
		return err
	}
	return o.lower.Walk(ctx, target, func(p string, entry fs.DirEntry, err error) error {
		if upper.Has(p) {
			return nil
		}
		return fn(p, entry, err)
	})
}

func (o overlayFS) Open(p string) (io.ReadCloser, error) {
	file, err := o.upper.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return o.lower.Open(p)
	}
	return file, err
}

func (m *Client) postOverlay(ctx context.Context, session, app, route, overlay string, result any) error {
	file, err := os.Open(overlay)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	token, err := m.controlToken(ctx)
	if err != nil {
		return err
	}
	return m.send(ctx, path.Join(protocol.APIPathSessions, session, "apps", app, route),
		apiRequest{Host: protocol.DevHost, Token: token, Body: file, ContentType: runtimecontract.OverlayMediaType}, result)
}

func overlayPlan(root, entry string, page bool) (runtimecontract.Plan, error) {
	source := os.DirFS(root)
	steps, err := recipe.Read(source)
	if err != nil {
		return runtimecontract.Plan{}, err
	}
	inputs := digest.SHA256.Digester()
	var buffer [32 * 1024]byte
	for _, name := range steps.Inputs {
		if err := hashOverlayInput(source, name, inputs.Hash(), buffer[:]); err != nil {
			if pathErr, ok := err.(*fs.PathError); ok {
				pathErr.Path = name
			}
			return runtimecontract.Plan{}, err
		}
	}
	plan := runtimecontract.Plan{Install: runtimecontract.Install{Inputs: inputs.Digest().String(), Commands: steps.Install}, Start: slices.Concat(steps.Serve, []string{entry})}
	if page {
		plan.Prepare = steps.Build
	}
	return plan, nil
}

func hashOverlayInput(source fs.FS, name string, hash io.Writer, buffer []byte) error {
	file, err := source.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	_, _ = fmt.Fprintf(hash, "%s\x00%d\x00", name, size)
	if n, err := io.CopyBuffer(hash, struct{ io.Reader }{file}, buffer); err != nil {
		return err
	} else if n != size {
		return &fs.PathError{Op: "read", Path: name, Err: fmt.Errorf("input size changed from %d to %d bytes", size, n)}
	}
	return nil
}
