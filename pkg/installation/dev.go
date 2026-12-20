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
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/fsnotify/fsnotify"
	"github.com/klauspost/compress/zstd"
	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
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
	editorFiles         = []string{"*~", "4913", ".*.sw?", ".#*", "#*#", "*___jb_*"}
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
func watchFiles() (fileWatcher, error)                                  { w, err := fsnotify.NewWatcher(); return fsnotifyWatcher{w}, err }

type devWatcher struct {
	watcher            fileWatcher
	metadata, contexts map[string]bool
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
	ok := false
	defer func() {
		if !ok {
			_ = watcher.Close()
		}
	}()
	w := &devWatcher{
		watcher: watcher, metadata: map[string]bool{manifest.file: true}, contexts: map[string]bool{},
		changes: make(chan devChange), output: output, done: make(chan struct{}), clock: clk,
	}
	for _, app := range manifest.Apps {
		if app.Descriptor != "" {
			w.metadata[app.Descriptor] = true
		}
		if app.Path == "" {
			continue
		}
		w.metadata[filepath.Join(app.Path, "server.json")], w.contexts[app.Path] = true, true
		rules, err := typegen.ReadSourceRules(app.Path)
		if err == nil {
			err = w.watchTree(rules, app.Path)
		}
		if err != nil {
			return nil, err
		}
	}
	for p := range w.metadata {
		if err := watcher.Add(filepath.Dir(p)); err != nil {
			return nil, fmt.Errorf("watch descriptor or manifest: %w", err)
		}
	}
	ok = true
	go w.run()
	return w, nil
}

func (w *devWatcher) watchTree(rules *typegen.SourceRules, dir string) error {
	return filepath.WalkDir(dir, func(p string, item fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) || err == nil && !item.IsDir() {
			return nil
		}
		if err != nil {
			return err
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
	switch filepath.Base(p) {
	case dockerignoreFile, ".gitignore", ".gitmodules", ".git":
		return true, w.watchTree(rules, filepath.Dir(p))
	}
	if dir && !below && op.Has(fsnotify.Create) {
		err = w.watchTree(rules, p)
	}
	return !ignored, err
}

func (w *devWatcher) run() {
	defer close(w.done)
	pending := devChange{contexts: map[string]bool{}}
	var debounce <-chan time.Time
	var output chan<- devChange
	events, errs := w.watcher.events()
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
			if slices.ContainsFunc(editorFiles, func(pat string) bool { ok, _ := filepath.Match(pat, filepath.Base(p)); return ok }) {
				continue
			}
			pending.manifest = pending.manifest || w.metadata[p]
			for root := range w.contexts {
				if rel, _ := filepath.Rel(root, p); filepath.IsLocal(rel) {
					changed, err := w.observe(root, p, event.Op)
					if changed {
						pending.contexts[root] = true
					}
					w.output.problem("file watcher", err)
				}
			}
			debounce = w.clock.After(devDebounce)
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
	manifest           manifestSpec
	apps               []string
	clock              clock.WithTickerAndDelayedExecution
	watch              func() (fileWatcher, error)
	options            buildOptions
	session            protocol.SessionResponse
	unapplied, rollout bool
	sent               map[string]string
	recording          map[string]context.CancelCauseFunc
	records            sync.WaitGroup
	accepted           map[string]*preparedTypes
	unlock             func()
}

func (d *devLoop) run(ctx context.Context, stdout io.Writer) error {
	watcher, err := newDevWatcher(d.manifest, d.watch, d.clock, d.options.output)
	if err != nil {
		return fmt.Errorf("watch build contexts: %w", err)
	}
	defer func() { _ = watcher.Close() }()
	started, session := d.clock.Now(), d.session.Name
	bgCtx, cancel := context.WithCancel(ctx)
	var bg sync.WaitGroup
	bg.Go(func() {
		ticker := d.clock.NewTicker(renewalInterval)
		defer ticker.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-ticker.C():
				_ = d.options.manager.Call(bgCtx, protocol.DevHost, protocol.ToolRenewSession, protocol.SessionRequest{Session: session}, nil)
			}
		}
	})
	if d.options.output.verbose {
		bg.Go(func() {
			input := protocol.SessionLogsRequest{SessionRequest: protocol.SessionRequest{Session: session}, Since: started.Format(time.RFC3339Nano)}
			if err := d.options.manager.StreamLogs(bgCtx, input, stdout); bgCtx.Err() == nil {
				d.options.output.problem("log stream", fmt.Errorf("stopped: %w", err))
			}
		})
	}
	defer func() { cancel(); bg.Wait() }()
	for ctx.Err() == nil {
		if err := d.options.manager.authorizeOperation(ctx, d.session); err != nil {
			return err
		}
		if d.rollout {
			if ready, err := SessionReady(d.session); err != nil {
				return err
			} else if ready {
				d.rollout = false
				started := d.regenerate(ctx)
				d.options.output.finishApps(true)
				if started {
					if err := d.options.manager.printEndpoints(stdout, d.options.output, "Ready", d.session.Name, d.manifest.Apps, false); err != nil {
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
		readCtx, stopRead := context.WithCancel(ctx)
		name, rev := d.session.Name, d.session.Revision
		type sessionRead struct {
			session protocol.SessionResponse
			err     error
		}
		read := make(chan sessionRead, 1)
		go func() {
			s, err := d.options.manager.awaitSession(readCtx, name, rev)
			if err != nil {
				select {
				case <-readCtx.Done():
					return
				case <-d.clock.After(workflowPoll):
				}
			}
			read <- sessionRead{s, err}
		}()
		select {
		case <-ctx.Done():
			stopRead()
			return nil
		case res := <-read:
			stopRead()
			if err := d.poll(res.session, res.err); err != nil {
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

func (d *devLoop) poll(current protocol.SessionResponse, err error) error {
	if expiry, parseErr := time.Parse(time.RFC3339Nano, d.session.ExpiresAt); parseErr == nil && !expiry.After(d.clock.Now()) {
		return errors.New("development session lease expired")
	}
	if status := HTTPStatus(err); status == http.StatusNotFound || status == http.StatusGone {
		return errors.New("development session is no longer available")
	}
	if signedOut(err) || errors.Is(err, errCredentialChanged) {
		return err
	}
	if err != nil {
		return nil
	}
	d.session = current
	cond := current.Condition(protocol.ConditionReady)
	if cond.Reason == protocol.ReasonLeaseExpired || cond.Reason == protocol.ReasonDeleting {
		return errors.New("development session is no longer active")
	}
	if cond.Status == protocol.ConditionTrue {
		d.options.output.problem("remote deployment", nil)
	}
	if !terminalCondition(cond) {
		return nil
	}
	msg := "remote session unavailable"
	if current.Condition(protocol.ConditionAvailable).Status == protocol.ConditionTrue {
		msg = "remote update failed; existing service remains available"
	}
	d.options.output.problem("remote deployment", fmt.Errorf("%s (generation %d): %s: %s", msg, current.Generation, cond.Reason, cond.Message))
	d.rollout = false
	d.options.output.finishApps(false)
	return nil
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
	if len(change.contexts) != 0 && d.reload(ctx, slices.DeleteFunc(slices.Clone(d.manifest.Apps), func(app manifestApp) bool { return !change.contexts[app.Path] })) && !d.rollout {
		d.regenerate(ctx)
	}
	if !d.rollout {
		d.options.output.finishApps(true)
	}
	return false
}

func (d *devLoop) apply(ctx context.Context) (bool, error) {
	manifest, err := resolveManifestFile(d.manifest.file)
	if err != nil {
		return false, err
	}
	manifest.sources = d.manifest.sources
	resolved, err := resolveManifest(ctx, d.options, manifest, d.session.Apps, d.apps...)
	if err != nil || reflect.DeepEqual(resolved.Apps, d.manifest.Apps) {
		return false, err
	}
	d.options.output.headline(deployingApps, tea.ProgramStateWorking)
	d.unlock()
	if d.unlock, err = lockSources(resolved); err != nil {
		d.unlock = func() {}
		return false, err
	}
	request, err := uploadManifest(ctx, resolved, nil, d.options)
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
		if !app.Inherited && !slices.ContainsFunc(desired.Apps, func(kept protocol.App) bool { return kept.Name == app.Name }) {
			remove = append(remove, app.Name)
		}
	}
	updated, err := replaceExecution(ctx, d.options.manager, d.session.Name, d.session, desired, remove...)
	if err != nil {
		return err
	}
	for _, app := range desired.Apps {
		d.options.output.status(app.Name, "building", tea.ProgramStateWorking)
	}
	for _, name := range remove {
		d.options.output.status(name, "removed", tea.ProgramStateDone)
	}
	d.session, d.rollout = updated, true
	return nil
}

func (m *Client) appContract(ctx context.Context, session, app string) (*typegen.Served, error) {
	answer := &typegen.Served{}
	return answer, m.Call(ctx, ControlPlane(session), protocol.ToolGetAppContract, protocol.AppRequest{SessionRequest: protocol.SessionRequest{Session: session}, App: app}, answer)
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
	if !d.reload(ctx, slices.DeleteFunc(slices.Clone(d.manifest.Apps), func(app manifestApp) bool {
		_, running := d.sent[app.Name]
		return running || len(app.resolved.Requires) != 0
	})) {
		return errUnstarted
	}
	opts := d.options
	opts.session = d.session.Name
	for {
		served, pending := map[string]*typegen.Served{}, map[string]bool{}
		for _, app := range d.manifest.Apps {
			if sent, running := d.sent[app.Name]; running {
				if answer, err := d.options.manager.appContract(ctx, d.session.Name, app.Name); err == nil {
					served[app.Name] = answer
				} else if sent != "" {
					return fmt.Errorf("%s: %w", app.Name, err)
				}
			}
			if app.Path != "" && d.sent[app.Name] == "" {
				pending[app.Name] = true
			}
		}
		manifest, last := d.manifest, len(pending) == 0
		manifest.Apps = slices.Clone(d.manifest.Apps)
		if !last {
			manifest.Apps = slices.DeleteFunc(manifest.Apps, func(app manifestApp) bool {
				return slices.ContainsFunc(app.resolved.Requires, func(r string) bool { return pending[r] })
			})
		}
		if err := prepareManifestTypes(ctx, manifest, d.session.Apps, opts, served); err != nil {
			seeded := len(d.sent)
			maps.DeleteFunc(d.sent, func(_, sent string) bool { return sent == "" })
			if len(d.sent) != seeded {
				return d.generate(ctx)
			}
			return err
		}
		for _, app := range manifest.Apps {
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
		if err := d.reloadApp(ctx, app); err != nil {
			reason, output := err.Error(), ""
			if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
				reason, output = failure.Message, failure.Output
			}
			d.options.output.failed(app.Name, reason, output)
			reloaded = false
		}
	}
	return reloaded
}

func (d *devLoop) reloadApp(ctx context.Context, app manifestApp) error {
	defer d.options.output.measure(app.Name, "reload")()
	if !slices.ContainsFunc(d.session.Apps, func(s protocol.App) bool { return s.Name == app.Name }) {
		return errors.New("application removed from the session")
	}
	dir, err := os.MkdirTemp("", "holon-overlay-")
	if err != nil {
		return err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	root := filepath.Join(dir, "source")
	if _, err = snapshotSource(app, root); err != nil {
		cleanup()
		return err
	}
	key, err := packSource(ctx, app, root, d.accepted[app.Name])
	if err != nil || key.String() == d.sent[app.Name] {
		cleanup()
		return err
	}
	d.options.output.status(app.Name, "building", tea.ProgramStateWorking)
	overlay, file, err := packOverlay(ctx, root)
	if err == nil {
		var result protocol.ReloadAppResult
		if err = d.options.manager.postOverlay(ctx, d.session.Name, app.Name, "source", file, &result); err == nil {
			d.sent[app.Name] = key.String()
			_, _ = io.WriteString(d.options.output.logs(), result.Output)
			d.record(ctx, app, overlay, file, cleanup)
			return nil
		}
	}
	delete(d.sent, app.Name)
	cleanup()
	return err
}

func (d *devLoop) record(parent context.Context, app manifestApp, overlay ocispec.Descriptor, file string, cleanup func()) {
	if cancel := d.recording[app.Name]; cancel != nil {
		cancel(errSourceSuperseded)
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	d.recording[app.Name] = cancel
	d.clock.AfterFunc(time.Minute, func() { cancel(errSourceUnrecorded) })
	session, upload := d.session.UID, &imageUpload{buildOptions: d.options, apps: []string{app.Name}}
	d.records.Go(func() {
		defer cleanup()
		uploaded := d.options.output.measure(app.Name, "source upload")
		err := upload.repository(ctx, app.Name, func(repo *remote.Repository, _ protocol.UploadGrant) error {
			f, err := os.Open(file)
			if err != nil {
				return err
			}
			defer f.Close()
			if err := repo.Blobs().Push(ctx, overlay, f); err != nil {
				return err
			}
			manifest, err := oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, runtimecontract.OverlayMediaType, oras.PackManifestOptions{Layers: []ocispec.Descriptor{overlay}})
			if err != nil {
				return err
			}
			return repo.Tag(ctx, manifest, session)
		})
		uploaded()
		if cause := cmp.Or(context.Cause(ctx), err); err != nil && cause != errSourceSuperseded {
			d.options.output.unrecorded(app.Name, cause)
		}
	})
}

func packSource(ctx context.Context, app manifestApp, root string, accepted *preparedTypes) (digest.Digest, error) {
	if accepted != nil {
		if err := accepted.prepared.WriteClients(app.Name, root); err != nil {
			return "", err
		}
	}
	entry, err := sourceAppEntry(app, root)
	if err != nil {
		return "", err
	}
	plan, err := overlayPlan(root, entry, accepted != nil && !accepted.unserved)
	if err != nil {
		return "", fmt.Errorf("%s: %w", app.Name, err)
	}
	if err := writeHolonFile(root, runtimecontract.PlanFile, plan); err != nil {
		return "", err
	}
	digester := digest.SHA256.Digester()
	err = writeStableTar(ctx, digester.Hash(), typegen.TypeOnly, root)
	return digester.Digest(), err
}

func writeHolonFile(root, name string, value any) error {
	data, _ := json.Marshal(value)
	target := filepath.Join(root, filepath.FromSlash(name))
	return errors.Join(os.MkdirAll(filepath.Dir(target), 0o755), os.WriteFile(target, data, 0o644))
}

func writeStableTar(ctx context.Context, w io.Writer, excluded []string, roots ...string) error {
	var matcher *patternmatcher.PatternMatcher
	if len(excluded) > 0 {
		var err error
		if matcher, err = patternmatcher.New(excluded); err != nil {
			return err
		}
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
			if matcher != nil {
				if skip, err := matcher.MatchesOrParentMatches(rel); err != nil || skip {
					return err
				}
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
	defer file.Close()
	digester := digest.SHA256.Digester()
	compressed, err := zstd.NewWriter(io.MultiWriter(file, digester.Hash()), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	if err := errors.Join(writeStableTar(ctx, compressed, nil, roots...), compressed.Close()); err != nil {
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
	defer file.Close()
	token, err := m.controlToken(ctx)
	if err != nil {
		return err
	}
	return m.send(ctx, protocol.DevHost, path.Join(protocol.APIPathSessions, session, "apps", app, route), token, file, runtimecontract.OverlayMediaType, nil, result)
}

func overlayPlan(root, entry string, page bool) (runtimecontract.Plan, error) {
	source := os.DirFS(root)
	steps, err := recipe.Read(source)
	if err != nil {
		return runtimecontract.Plan{}, err
	}
	inputs := digest.SHA256.Digester()
	for _, name := range steps.Inputs {
		data, err := fs.ReadFile(source, name)
		if err != nil {
			return runtimecontract.Plan{}, err
		}
		_, _ = fmt.Fprintf(inputs.Hash(), "%s\x00%d\x00", name, len(data))
		_, _ = inputs.Hash().Write(data)
	}
	plan := runtimecontract.Plan{Install: runtimecontract.Install{Inputs: inputs.Digest().String(), Commands: steps.Install}, Start: slices.Concat(steps.Serve, []string{entry})}
	if page {
		plan.Prepare = steps.Build
	}
	return plan, nil
}
