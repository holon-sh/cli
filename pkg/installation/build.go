package installation

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

const buildSessionSeconds = 60 * 60

//go:embed bridge-payloads/*
var bridgePayloads embed.FS

var (
	bridges, _      = fs.Sub(bridgePayloads, "bridge-payloads")
	checkedLayers   sync.Map
	contractRunners = map[string]struct {
		program string
		check   []string
	}{
		"typescript": {"node", []string{"node"}},
		"python":     {".venv/bin/python", []string{"uv", "run", "--no-sync", "--with", "mypy==2.4.0", "python"}},
	}
)

type buildOptions struct {
	manager    *Client
	host       protocol.Host
	session    string
	build      *buildSession
	Env        []string
	HTTPClient *http.Client
	output     *progressOutput
}

type preparedTypes struct {
	prepared    *typegen.Prepared
	root, entry string
	fingerprint string
	recipe      recipe.Recipe
	metadata    *typegen.Metadata
	unserved    bool
}

func poll(ctx context.Context, interval time.Duration, fn func(context.Context) (bool, error)) error {
	for {
		if done, err := fn(ctx); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func imageRepository(name, grant string, client *http.Client) (*remote.Repository, error) {
	repo, err := remote.NewRepository(name)
	if err != nil {
		return nil, err
	}
	cred := auth.StaticCredential(repo.Reference.Registry, auth.Credential{Username: protocol.UploadUsername, Password: grant})
	if grant == "" {
		if cred, err = typegen.DockerCredential(nil); err != nil {
			return nil, err
		}
	}
	repo.Client = &auth.Client{Client: cmp.Or(client, retry.DefaultClient), Cache: auth.NewCache(), Credential: cred}
	return repo, nil
}

func sourceRepository(image string, client *http.Client) (*remote.Repository, error) {
	named, err := ociimage.Parse(image)
	if err != nil {
		return nil, err
	}
	return imageRepository(named.Name(), "", client)
}

func forEachApp(ctx context.Context, apps []manifestApp, fn func(context.Context, *manifestApp) error) error {
	group, ctx := errgroup.WithContext(ctx)
	for i := range apps {
		app := &apps[i]
		group.Go(func() error { return fn(ctx, app) })
	}
	return group.Wait()
}

func shipApps(ctx context.Context, apps []manifestApp, upload *imageUpload, options buildOptions) error {
	return forEachApp(ctx, apps, func(ctx context.Context, app *manifestApp) error {
		if app.Path != "" || app.resolved.Remote != nil {
			return nil
		}
		defer options.output.measure(app.Name, "build and upload")()
		if app.resolved.pkg != nil {
			build, err := importRegistryBuild(ctx, options.manager, options.host, *app)
			app.resolved.Image, app.resolved.Port = build.Image, build.Runtime.Port
			return err
		}
		var err error
		app.resolved.Image, err = upload.push(ctx, *app, func(repo *remote.Repository, _ protocol.UploadGrant) (ocispec.Descriptor, error) {
			source, err := sourceRepository(app.resolved.Image, options.HTTPClient)
			if err != nil {
				return ocispec.Descriptor{}, fmt.Errorf("import %s: %w", app.Name, err)
			}
			image, err := ociimage.Copy(ctx, source, repo, app.resolved.Image)
			if err != nil {
				return image, fmt.Errorf("import %s: %w", app.Name, err)
			}
			if app.resolved.stdio {
				opts := ociimage.AdaptOptions{Origin: options.manager.baseURL, Source: repo.Reference.String() + "@" + image.Digest.String(), CheckedLayers: &checkedLayers, Bridges: bridges}
				if image, err = ociimage.Rewrite(ctx, repo, image, func(c *ociimage.Image) error { return ociimage.AdaptRuntime(ctx, repo, c, opts) }); err != nil {
					return image, fmt.Errorf("adapt stdio app %s: %w", app.Name, err)
				}
			}
			return image, nil
		})
		return err
	})
}

func importRegistryBuild(ctx context.Context, manager *Client, host protocol.Host, app manifestApp) (build protocol.ResolvedAppBuild, err error) {
	var imported protocol.Import
	if err = manager.Call(ctx, host, protocol.ToolImportRegistryPackage, protocol.ImportRegistryPackageRequest{App: app.Name, Registry: *app.resolved.pkg}, &imported); err == nil {
		err = poll(ctx, workflowPoll, func(ctx context.Context) (bool, error) {
			if err := manager.Call(ctx, host, protocol.ToolGetImport, protocol.GetImportRequest{ID: imported.ID}, &imported); err != nil {
				return false, err
			}
			if imported.Phase == protocol.PhaseFailed {
				return false, errors.New("import failed: " + imported.Message)
			}
			return imported.Build != nil, nil
		})
	}
	if err != nil {
		return build, fmt.Errorf("import %s: %w", app.Name, err)
	}
	if err = manager.Call(ctx, host, protocol.ToolResolveAppBuild, *imported.Build, &build); err == nil && len(build.UnsupportedReasons) != 0 {
		err = errors.New(strings.Join(build.UnsupportedReasons, "; "))
	}
	return build, err
}

type imageUpload struct {
	buildOptions
	apps []string

	mu           sync.Mutex
	grant        protocol.UploadGrant
	renewed      bool
	repositories map[string]*remote.Repository
}

func (u *imageUpload) destination(ctx context.Context, app, rejected string) (*remote.Repository, protocol.UploadGrant, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.grant.Registry == "" || rejected != "" && rejected == u.grant.Grant && !u.renewed {
		var grant protocol.UploadGrant
		var err error
		if prefix := u.manager.info.ImageRepositoryPrefix; prefix != "" {
			reg, repo, _ := strings.Cut(prefix, "/")
			repos := make(map[string]string, len(u.apps))
			for _, name := range u.apps {
				repos[name] = repo + "/" + name
			}
			grant = protocol.UploadGrant{Registry: reg, Repositories: repos}
		} else {
			err = u.manager.Call(ctx, u.host, protocol.ToolUploadGrant, protocol.UploadRequest{Apps: u.apps}, &grant)
		}
		if err == nil {
			switch {
			case !protocol.ValidRegistryHost(grant.Registry):
				err = errors.New("upload grant has an invalid registry")
			case grant.Grant != "" && !validToken(grant.Grant):
				err = errors.New("upload grant is invalid")
			default:
				if i := slices.IndexFunc(u.apps, func(name string) bool { return !protocol.ValidRepository(grant.Repositories[name]) }); i >= 0 {
					err = fmt.Errorf("upload grant has an invalid repository for %s", u.apps[i])
				}
			}
		}
		if err != nil {
			return nil, grant, err
		}
		if u.grant.Registry != "" {
			if grant.Registry != u.grant.Registry || !maps.Equal(grant.Repositories, u.grant.Repositories) {
				return nil, grant, errors.New("upload destination changed during renewal")
			}
			u.renewed = true
		}
		u.grant, u.repositories = grant, map[string]*remote.Repository{}
	}
	if u.repositories[app] == nil {
		repo, err := imageRepository(u.grant.Registry+"/"+u.grant.Repositories[app], u.grant.Grant, u.HTTPClient)
		if err != nil {
			return nil, u.grant, err
		}
		u.repositories[app] = repo
	}
	return u.repositories[app], u.grant, nil
}

func (u *imageUpload) repository(ctx context.Context, app string, op func(*remote.Repository, protocol.UploadGrant) error) error {
	repo, grant, err := u.destination(ctx, app, "")
	if err != nil {
		return err
	}
	err = op(repo, grant)
	if resp, ok := errors.AsType[*errcode.ErrorResponse](err); grant.Grant != "" && ok && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		if repo, grant, err = u.destination(ctx, app, grant.Grant); err == nil {
			err = op(repo, grant)
		}
	}
	return err
}

func (u *imageUpload) push(ctx context.Context, app manifestApp, image func(*remote.Repository, protocol.UploadGrant) (ocispec.Descriptor, error)) (ref string, err error) {
	err = u.repository(ctx, app.Name, func(repo *remote.Repository, grant protocol.UploadGrant) error {
		pushed, err := image(repo, grant)
		if err != nil {
			return err
		}
		if u.host == protocol.AdminHost && grant.Grant != "" {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			if _, err = appartifact.Publish(ctx, repo, pushed, mcpregistry.BuildRecord(app.resolved.App, app.resolved.descriptor), u.host); err != nil {
				return err
			}
		}
		ref = repo.Reference.String() + "@" + pushed.Digest.String()
		return nil
	})
	return ref, err
}

type buildSession struct {
	manager *Client
	output  *progressOutput
	session protocol.SessionResponse
	sources map[string]*manifestApp
}

func (b *buildSession) start(ctx context.Context, apps []*manifestApp, dependencies []protocol.App) error {
	if len(apps)+len(dependencies) == 0 {
		return nil
	}
	b.sources = map[string]*manifestApp{}
	req := protocol.AppsRequest{TTLSeconds: new(int64(buildSessionSeconds))}
	for _, app := range apps {
		if b.manager.info.ImageRepositoryPrefix != "" {
			return fmt.Errorf("%s: holon deploy builds source apps in the installation's registry, which this installation turns off; ship it as an image: app", app.Name)
		}
		p := app.resolved.types
		var err error
		if p.entry, err = sourceAppEntry(*app, p.root); err != nil {
			return err
		}
		if p.recipe, err = recipe.Read(os.DirFS(p.root)); err != nil {
			return fmt.Errorf("%s: %w; ship it as an image: app", app.Name, err)
		}
		b.sources[app.Path] = app
		req.Apps = append(req.Apps, protocol.App{Name: app.Name, Source: true, Access: &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{}}}})
	}
	for _, app := range dependencies {
		app.Requires, app.MayAct = nil, nil
		req.Apps = append(req.Apps, app)
	}
	created := b.output.measure("build session", "create")
	err := b.manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, req, &b.session)
	created()
	if err != nil {
		return err
	}
	b.session, err = waitSessionReady(ctx, b.manager, b.session, b.output)
	return err
}

func (b *buildSession) close(ctx context.Context) error {
	if b.session.Name == "" {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	return b.manager.DeleteSession(cleanup, b.session.Name, b.session.UID, true)
}

func (b *buildSession) extract(ctx context.Context, language, toolingDir string, args []string, stdout io.Writer) error {
	app := b.sources[args[0]]
	p := app.resolved.types
	defer b.output.measure(app.Name, "contract")()
	dir, err := os.MkdirTemp("", "holon-contract-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	holon := filepath.Join(dir, "holon")
	if err := os.CopyFS(filepath.Join(holon, ".holon", "tooling"), os.DirFS(filepath.Join(toolingDir, language))); err != nil {
		return err
	}
	cmd := slices.Concat([]string{contractRunners[language].program}, typegen.RunnerCommand(language, path.Join(".holon", "tooling")), []string{"."}, args[1:])
	reply, err := b.build(ctx, app.Name, []string{holon, p.root}, runtimecontract.Plan{Install: runtimecontract.Install{Commands: p.recipe.Deploy.Install}}, runtimecontract.Build{Run: cmd})
	if err != nil {
		return err
	}
	if reply.Ran.ExitCode != 0 {
		return &typegen.RunnerError{Status: reply.Ran.ExitCode, Stderr: reply.Ran.Stderr}
	}
	_, err = io.WriteString(stdout, reply.Ran.Stdout)
	return err
}

func (b *buildSession) build(ctx context.Context, app string, roots []string, plan runtimecontract.Plan, build runtimecontract.Build) (reply runtimecontract.BuildReply, err error) {
	if err = errors.Join(writeHolonFile(roots[0], runtimecontract.PlanFile, plan), writeHolonFile(roots[0], runtimecontract.BuildFile, build)); err != nil {
		return reply, err
	}
	_, file, err := packOverlay(ctx, roots...)
	if err != nil {
		return reply, err
	}
	defer os.Remove(file)
	if err = b.manager.postOverlay(ctx, b.session.Name, app, "build", file, &reply); err == nil {
		return reply, nil
	}
	if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
		return reply, fmt.Errorf("build %s: %s\n%s", app, failure.Message, strings.TrimSpace(failure.Output))
	}
	return reply, fmt.Errorf("build %s: %w", app, err)
}

func buildSource(ctx context.Context, app manifestApp, upload *imageUpload, options buildOptions) (string, error) {
	p := app.resolved.types
	if err := p.prepared.WriteClients(app.Name, p.root); err != nil {
		return "", err
	}
	build := runtimecontract.Build{Freeze: &p.recipe.Deploy.Freeze}
	if checked, lang, ok := p.prepared.CheckEntry(app.Name); ok {
		build.Run = slices.Concat(contractRunners[lang].check, typegen.CheckArgs(lang, checked, typegen.IsFile(filepath.Join(p.root, "tsconfig.json")), "/dev/null"))
	}
	built := options.output.measure(app.Name, "build")
	reply, err := options.build.build(ctx, app.Name, []string{p.root}, runtimecontract.Plan{Install: runtimecontract.Install{Commands: p.recipe.Deploy.Install}, Prepare: p.recipe.Deploy.Build}, build)
	built()
	if err != nil {
		return "", err
	}
	if reply.Ran != nil && reply.Ran.ExitCode != 0 {
		return "", fmt.Errorf("%s does not type-check against its typed contracts:\n%s", app.Name, strings.TrimSpace(reply.Ran.Stdout+reply.Ran.Stderr))
	}
	frozen, err := digest.Parse(reply.Image)
	if err != nil {
		return "", fmt.Errorf("build %s: the build froze no image: %w", app.Name, err)
	}
	defer options.output.measure(app.Name, "assemble")()
	return upload.push(ctx, app, func(repo *remote.Repository, grant protocol.UploadGrant) (ocispec.Descriptor, error) {
		dev, err := remote.NewRepository(grant.Registry + "/" + protocol.BaseRepository)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		dev.Client = repo.Client
		ctx := auth.AppendRepositoryScope(auth.AppendRepositoryScope(ctx, repo.Reference, auth.ActionPull, auth.ActionPush), dev.Reference, auth.ActionPull)
		var labels map[string]string
		if d := app.resolved.descriptor; d != nil {
			labels = map[string]string{
				"io.modelcontextprotocol.server.name": d.Name, ocispec.AnnotationTitle: cmp.Or(d.Title, d.Name),
				ocispec.AnnotationVersion: d.Version, ocispec.AnnotationDescription: d.Description,
				ocispec.AnnotationURL: d.WebsiteURL, ocispec.AnnotationSource: d.Repository.URL,
			}
		}
		manifest, err := assembleImage(ctx, repo, dev, frozen, slices.Concat(p.recipe.Serve, []string{p.entry}), labels)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		entries, ann := []ocispec.Descriptor{manifest}, map[string]string{}
		if p.metadata != nil {
			meta, ownDigest, err := pushTypeMetadata(ctx, repo, p.metadata, p.prepared.Documents())
			if err != nil {
				return ocispec.Descriptor{}, err
			}
			entries, ann[ociimage.DigestAnnotation] = append(entries, meta), ownDigest
		}
		return oras.PushBytes(ctx, repo, ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", entries, ann))
	})
}

func assembleImage(ctx context.Context, repo, dev *remote.Repository, frozen digest.Digest, start []string, labels map[string]string) (ocispec.Descriptor, error) {
	var frozenManifest ocispec.Manifest
	if err := ociimage.FetchReferenceJSON(ctx, repo, frozen.String(), &frozenManifest); err != nil {
		return ocispec.Descriptor{}, err
	}
	base, err := digest.Parse(frozenManifest.Annotations[ocispec.AnnotationBaseImageDigest])
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("the image the build pushed has no %s annotation naming its base image", ocispec.AnnotationBaseImageDigest)
	}
	var frozenConfig ocispec.Image
	if err := ociimage.FetchJSON(ctx, repo, frozenManifest.Config, &frozenConfig); err != nil {
		return ocispec.Descriptor{}, err
	}
	named := dev.Reference
	named.Reference = base.String()
	missing := fmt.Errorf("the registry does not hold the development image %s yet; it is copied there after each upgrade, so deploy again in a minute", named)
	var index ocispec.Index
	if err = ociimage.FetchReferenceJSON(ctx, dev, named.Reference, &index); errors.Is(err, errdef.ErrNotFound) {
		return ocispec.Descriptor{}, missing
	} else if err != nil {
		return ocispec.Descriptor{}, err
	}
	i := slices.IndexFunc(index.Manifests, func(c ocispec.Descriptor) bool {
		return c.Platform != nil && c.Platform.OS == frozenConfig.OS && c.Platform.Architecture == frozenConfig.Architecture
	})
	if i < 0 {
		return ocispec.Descriptor{}, fmt.Errorf("the development image has no %s/%s image", frozenConfig.OS, frozenConfig.Architecture)
	}
	child := index.Manifests[i]
	data, err := content.FetchAll(ctx, dev, child)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	assembled, err := ociimage.Edit(ctx, dev, repo, child.MediaType, data, func(img *ociimage.Image) error {
		mounts, mountCtx := errgroup.WithContext(ctx)
		for _, layer := range img.Layers {
			mounts.Go(func() error { return repo.Mount(mountCtx, layer, dev.Reference.Repository, func() (io.ReadCloser, error) { return nil, missing }) })
		}
		img.Config = cmp.Or(img.Config, &ociimage.ImageConfig{})
		prod := []string{"HOME=/tmp", "NODE_ENV=production", "PYTHONUNBUFFERED=1"}
		env := slices.DeleteFunc(slices.Clone(img.Config.Env), func(e string) bool {
			k, _, _ := strings.Cut(e, "=")
			return slices.ContainsFunc(prod, func(v string) bool { return strings.HasPrefix(v, k+"=") })
		})
		if len(labels) > 0 && img.Config.Labels == nil {
			img.Config.Labels = map[string]string{}
		}
		maps.Copy(img.Config.Labels, labels)
		img.Config.Entrypoint, img.Config.Cmd, img.Config.WorkingDir, img.Config.Env = start, nil, frozenConfig.Config.WorkingDir, append(env, prod...)
		for i, layer := range frozenManifest.Layers {
			img.AppendLayer(layer, frozenConfig.RootFS.DiffIDs[i], appartifact.FrozenBy)
		}
		return mounts.Wait()
	})
	assembled.Platform = child.Platform
	return assembled, err
}

func lockSources(manifest manifestSpec) (func(), error) {
	var consumers []typegen.Consumer
	for _, app := range manifest.Apps {
		if app.Path != "" {
			consumers = append(consumers, typegen.Consumer{Name: app.Name, Dir: app.Path})
		}
	}
	return typegen.AcquireLocks(consumers)
}

func snapshotPathApps(apps []manifestApp) (cleanup func(), err error) {
	parent, err := os.MkdirTemp("", "holon-types-")
	if err != nil {
		return nil, err
	}
	cleanup = func() { _ = os.RemoveAll(parent) }
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	for i := range apps {
		app := &apps[i]
		if app.Path == "" {
			continue
		}
		if clientutil.PathInside(parent, app.Path) {
			return nil, fmt.Errorf("%s: build metadata must be outside application source", app.Name)
		}
		p := &preparedTypes{root: filepath.Join(parent, "sources", app.Name)}
		if p.fingerprint, err = snapshotSource(*app, p.root); err != nil {
			return nil, err
		}
		app.resolved.types = p
	}
	return cleanup, nil
}

func pathConsumers(apps []manifestApp, served map[string]*typegen.Served, output *progressOutput) (pathApps []*manifestApp, consumers []typegen.Consumer, byApp map[string]typegen.Server, typed map[string]bool, err error) {
	byApp, typed = map[string]typegen.Server{}, map[string]bool{}
	for i := range apps {
		app := &apps[i]
		if app.Path == "" {
			continue
		}
		answer, ok := served[app.Name]
		if ok {
			findings, checkErr := answer.Check(app.resolved.Access.Tools)
			if checkErr != nil {
				return nil, nil, nil, nil, fmt.Errorf("%s: %w", app.Name, checkErr)
			}
			output.findings(app.Name, findings)
		}
		if app.resolved.types == nil {
			app.resolved.types = &preparedTypes{}
		}
		app.resolved.types.unserved = served != nil && !ok
		consumer, cErr := typegen.AppConsumer(app.Name, app.Path)
		if cErr == nil && consumer != nil && consumer.Server.Dir != "" && consumer.Server.Dir != app.Path {
			cErr = fmt.Errorf("holon dev and holon deploy run the server entry at an app's root, and this app keeps its MCP server in %s; ship it as an image: app", consumer.Server.Dir)
		}
		if cErr != nil {
			return nil, nil, nil, nil, fmt.Errorf("%s: %w", app.Name, cErr)
		}
		pathApps, byApp[app.Name] = append(pathApps, app), typegen.Path{Dir: app.Path, Served: answer}
		if consumer != nil {
			if app.resolved.types.unserved {
				consumer.Server, consumer.ServerUnread = typegen.Path{}, consumer.Server.Dir != ""
			} else if consumer.Server.Dir == app.Path {
				consumer.Server.Served = answer
			}
			for _, name := range app.resolved.Requires {
				typed[name] = true
			}
			consumers = append(consumers, *consumer)
		}
	}
	return pathApps, consumers, byApp, typed, nil
}

func prepareManifestTypes(ctx context.Context, manifest manifestSpec, deployed []protocol.App, options buildOptions, served map[string]*typegen.Served) error {
	defer options.output.measure("apps", "prepare contracts")()
	typeOpts := typegen.Options{Env: options.Env, HTTPClient: options.HTTPClient, Stderr: options.output.logs()}
	pathApps, consumers, byApp, typed, err := pathConsumers(manifest.Apps, served, options.output)
	if err != nil {
		return err
	}
	if options.host == protocol.DevHost {
		if err := typegen.MapClients(consumers, typeOpts); err != nil {
			return err
		}
	}
	var started []protocol.App
	needed := maps.Clone(typed)
	for _, app := range manifest.Apps {
		if app.Path == "" && typed[app.Name] {
			started = append(started, app.resolved.App)
		}
		for name := range app.resolved.expects {
			needed[name] = true
		}
	}
	running := options.session
	if options.build != nil {
		if err := options.build.start(ctx, pathApps, started); err != nil {
			return err
		}
		running, typeOpts.Run = options.build.session.Name, options.build.extract
	}
	unread := map[string]error{}
	fetchDoc := func(session, name string, installed bool) error {
		answer, docErr := options.manager.appContract(ctx, session, name)
		var doc *typegen.Document
		if docErr == nil {
			doc, docErr = answer.Document(name)
		}
		if installed && HTTPStatus(docErr) == http.StatusNotFound {
			return fmt.Errorf("%s is neither an app in this project nor on the installation; declare it in holon.yaml or add it to the installation", name)
		}
		if docErr != nil {
			unread[name] = docErr
		} else {
			byApp[name] = doc
		}
		return nil
	}
	for _, app := range started {
		_ = fetchDoc(running, app.Name, false)
	}
	for _, name := range manifest.installed() {
		if !needed[name] && slices.ContainsFunc(deployed, func(a protocol.App) bool { return !a.Inherited && a.Name == name }) {
			continue
		}
		if err := fetchDoc(cmp.Or(options.session, protocol.ProductionName), name, true); err != nil {
			return err
		}
	}
	var reported []error
	for _, name := range slices.Sorted(maps.Keys(unread)) {
		reported = append(reported, fmt.Errorf("%s: %w", name, unread[name]))
	}
	options.output.problem("MCP contracts", errors.Join(reported...))
	for i := range consumers {
		app := manifest.Apps[slices.IndexFunc(manifest.Apps, func(a manifestApp) bool { return a.Name == consumers[i].Name })]
		for _, name := range app.resolved.Requires {
			if server, ok := byApp[name]; ok {
				consumers[i].Sources = append(consumers[i].Sources, typegen.Source{Alias: name, Server: server})
			}
		}
	}
	prepared, err := typegen.Prepare(ctx, consumers, typeOpts)
	if err != nil {
		return err
	}
	metadata, servers := prepared.Metadata(), prepared.Servers()
	for name, server := range byApp {
		if doc, ok := server.(*typegen.Document); ok {
			metadata[name] = doc.Metadata
		}
	}
	for _, app := range pathApps {
		p := app.resolved.types
		p.prepared, p.metadata, app.resolved.descriptor = prepared, metadata[app.Name], cmp.Or(app.resolved.descriptor, servers[app.Name])
		if d := app.resolved.descriptor; d != nil && p.metadata == nil {
			p.metadata = &typegen.Metadata{Identity: typegen.Identity{Name: d.Name, Version: d.Version}}
		}
		metadata[app.Name] = p.metadata
	}
	if options.host == protocol.DevHost {
		if err := prepared.Write(io.Discard); err != nil {
			return err
		}
	}
	for _, app := range manifest.Apps {
		for _, name := range slices.Sorted(maps.Keys(app.resolved.expects)) {
			idx := slices.IndexFunc(manifest.Apps, func(a manifestApp) bool { return a.Name == name })
			if unread[name] == nil && (idx < 0 || manifest.Apps[idx].Path != "") {
				if changes := typegen.Changes(app.resolved.expects[name], metadata[name]); len(changes) != 0 {
					return fmt.Errorf("%s has changed the typed contract expected by %s (%s); rebuild and publish the caller", name, app.Name, strings.Join(changes, ", "))
				}
			}
		}
	}
	return nil
}

func currentTypeSources(apps []manifestApp) error {
	for _, app := range apps {
		if p := app.resolved.types; p != nil {
			if fp, err := snapshotSource(app, ""); err != nil {
				return err
			} else if fp != p.fingerprint {
				return errors.New("application source changed during preparation; discarding the superseded update")
			}
		}
	}
	return nil
}

func pushTypeMetadata(ctx context.Context, repo *remote.Repository, metadata *typegen.Metadata, docs map[string]*typegen.Document) (ocispec.Descriptor, string, error) {
	own, err := typegen.NewDocument(metadata)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	blobs := []*typegen.Document{own}
	for _, alias := range slices.Sorted(maps.Keys(metadata.Requires)) {
		blobs = append(blobs, docs[metadata.Requires[alias]])
	}
	layers := make([]ocispec.Descriptor, len(blobs))
	for i, blob := range blobs {
		if layers[i], err = oras.PushBytes(ctx, repo, ociimage.ContractMediaType, blob.Data); err != nil {
			return ocispec.Descriptor{}, "", err
		}
	}
	desc, err := oras.PackManifest(ctx, repo, oras.PackManifestVersion1_1, ociimage.ContractMediaType, oras.PackManifestOptions{
		Layers: layers, ManifestAnnotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"},
	})
	desc.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	return desc, own.Digest, err
}

func imageExpectations(ctx context.Context, image string, options buildOptions) (string, map[string]*typegen.Metadata, error) {
	repo, err := sourceRepository(image, options.HTTPClient)
	if err != nil {
		return "", nil, err
	}
	desc, err := repo.Resolve(ctx, image)
	if err != nil {
		return "", nil, fmt.Errorf("resolve %s: %w", image, err)
	}
	pinned := repo.Reference.String() + "@" + desc.Digest.String()
	own, err := typegen.ReadDocument(ctx, repo, desc)
	if own == nil || err != nil {
		return pinned, nil, err
	}
	expects := make(map[string]*typegen.Metadata, len(own.Requires))
	for alias, ref := range own.Requires {
		expected, err := typegen.FetchDocument(ctx, repo.Blobs(), ref)
		if err != nil {
			return "", nil, fmt.Errorf("%s: fetch expected %s contract %s: %w", image, alias, ref, err)
		}
		expects[alias] = expected.Metadata
	}
	return pinned, expects, nil
}
