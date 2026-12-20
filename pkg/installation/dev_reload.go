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
	"os"
	"path"
	"path/filepath"
	"slices"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/tonistiigi/fsutil"
	fstypes "github.com/tonistiigi/fsutil/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry/remote"

	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

func (d *devLoop) served(ctx context.Context) (map[string]*typegen.Served, error) {
	served := map[string]*typegen.Served{}
	for _, app := range d.manifest.Apps {
		if sent, running := d.sent[app.Name]; running {
			if answer, err := d.options.manager.appContract(ctx, d.session.Name, app.Name); err == nil {
				served[app.Name] = answer
			} else if sent != "" {
				return nil, fmt.Errorf("%s: %w", app.Name, err)
			}
		}
	}
	return served, nil
}

func (m *Client) appContract(ctx context.Context, session, app string) (*typegen.Served, error) {
	answer := &typegen.Served{}
	request := protocol.AppRequest{SessionRequest: protocol.SessionRequest{Session: session}, App: app}
	return answer, m.Call(ctx, ControlPlane(session), protocol.ToolGetAppContract, request, answer)
}

func (m *Client) appDocument(ctx context.Context, session, app string) (*typegen.Document, error) {
	answer, err := m.appContract(ctx, session, app)
	if err != nil {
		return nil, err
	}
	return answer.Document(app)
}

var (
	errUnstarted        = errors.New("an app did not start from its source")
	errSourceSuperseded = errors.New("superseded by a newer save")
	errSourceUnrecorded = errors.New("no answer within a minute")
)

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
	for {
		served, err := d.served(ctx)
		if err != nil {
			return err
		}
		manifest := d.manifest
		apps, last := d.readyApps()
		manifest.Apps = apps
		prepared, _, err := prepareManifestTypes(ctx, manifest, d.options, d.session.Name, served)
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
	removed := sets.New[string]()
	for _, app := range apps {
		if app.Path != "" {
			removed.Insert(app.Name)
		}
	}
	if len(removed) == 0 {
		return true
	}
	for _, current := range d.session.Apps {
		removed.Delete(current.Name)
	}
	reloaded := true
	for _, app := range apps {
		if app.Path == "" {
			continue
		}
		if err := d.reloadApp(ctx, app, removed.Has(app.Name)); err != nil {
			reason := err.Error()
			if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
				reason = failure.Message
				_, _ = io.WriteString(d.options.output.logs(), failure.Output)
			}
			d.fail(app.Name, reason)
			reloaded = false
		}
	}
	return reloaded
}

func (d *devLoop) readyApps() ([]manifestApp, bool) {
	pending := sets.New[string]()
	for _, app := range d.manifest.Apps {
		if app.Path != "" && d.sent[app.Name] == "" {
			pending.Insert(app.Name)
		}
	}
	if len(pending) == 0 {
		return d.manifest.Apps, true
	}
	return slices.DeleteFunc(slices.Clone(d.manifest.Apps), func(app manifestApp) bool {
		return pending.HasAny(app.resolved.Requires...)
	}), false
}

func (d *devLoop) reloadApp(ctx context.Context, app manifestApp, removed bool) error {
	defer d.options.output.measure(app.Name, "reload")()
	if removed {
		return errors.New("application removed from the session")
	}
	directory, err := os.MkdirTemp("", "holon-overlay-")
	if err != nil {
		return err
	}
	cleanup := func() { _ = os.RemoveAll(directory) }
	root := filepath.Join(directory, "source")
	var key digest.Digest
	if _, err = snapshotSource(app, root); err == nil {
		key, err = packSource(ctx, app, root, d.accepted[app.Name])
	}
	if err == nil && key.String() != d.sent[app.Name] {
		d.begin(app.Name)
		var overlay ocispec.Descriptor
		var file string
		var result protocol.ReloadAppResult
		if overlay, file, err = packOverlay(ctx, root); err == nil {
			if err = d.options.manager.postOverlay(ctx, d.session.Name, app.Name, "source", file, &result); err == nil {
				d.sent[app.Name] = key.String()
				_, _ = io.WriteString(d.options.output.logs(), result.Output)
				d.record(ctx, app, overlay, file, cleanup)
				return nil
			}
		}
		delete(d.sent, app.Name)
	}
	cleanup()
	return err
}

func (d *devLoop) record(ctx context.Context, app manifestApp, overlay ocispec.Descriptor, path string, cleanup func()) {
	if cancel := d.recording[app.Name]; cancel != nil {
		cancel(errSourceSuperseded)
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	d.recording[app.Name] = cancel
	d.clock.AfterFunc(time.Minute, func() { cancel(errSourceUnrecorded) })
	session, upload := d.session.UID, newImageUpload(d.options, manifestSpec{Apps: []manifestApp{app}})
	d.records.Go(func() {
		defer cleanup()
		uploaded := d.options.output.measure(app.Name, "source upload")
		err := func() error {
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			defer func() { _ = file.Close() }()
			return upload.repository(ctx, app.Name, func(repository *remote.Repository, _ protocol.UploadGrant) error {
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
		}()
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
	// A page is built once the clients it may import are in the source.
	plan, err := overlayPlan(root, entry, accepted != nil && !accepted.unserved)
	if err != nil {
		return "", fmt.Errorf("%s: %w", app.Name, err)
	}
	if err := writeHolonFile(root, runtimecontract.PlanFile, plan); err != nil {
		return "", err
	}
	read, err := stableSource(root, typegen.TypeOnly)
	if err != nil {
		return "", err
	}
	digester := digest.SHA256.Digester()
	err = fsutil.WriteTar(ctx, read, digester.Hash())
	return digester.Digest(), err
}

func stableSource(root string, excluded []string) (fsutil.FS, error) {
	source, err := fsutil.NewFS(root)
	if err != nil {
		return nil, err
	}
	return fsutil.NewFilterFS(source, &fsutil.FilterOpt{Map: stableStat, ExcludePatterns: excluded})
}

func writeHolonFile(root, name string, value any) error {
	data, _ := json.Marshal(value)
	target := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0o644)
}

func packOverlay(ctx context.Context, root string) (ocispec.Descriptor, string, error) {
	stable, err := stableSource(root, nil)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	name := root + ".tar.zst"
	file, err := os.Create(name)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	defer func() { _ = file.Close() }()
	digester := digest.SHA256.Digester()
	compressed, err := zstd.NewWriter(io.MultiWriter(file, digester.Hash()), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	if err := errors.Join(fsutil.WriteTar(ctx, stable, compressed), compressed.Close()); err != nil {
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
	request := apiRequest{Host: protocol.DevHost, Token: token, Body: file, ContentType: runtimecontract.OverlayMediaType}
	return m.send(ctx, path.Join(protocol.APIPathSessions, session, "apps", app, route), request, result)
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

func stableStat(_ string, s *fstypes.Stat) fsutil.MapResult {
	owner := s.Mode & 0o700
	s.Mode = s.Mode&^0o777 | owner | owner>>3&0o050 | owner>>6&0o005
	s.ModTime, s.Uid, s.Gid, s.Xattrs = 0, 0, 0, nil
	return fsutil.MapResultKeep
}
