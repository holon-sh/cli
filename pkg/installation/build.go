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
	"k8s.io/apimachinery/pkg/util/wait"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

//go:embed bridge-payloads/*
var bridgePayloads embed.FS

var (
	bridges, _    = fs.Sub(bridgePayloads, "bridge-payloads")
	checkedLayers sync.Map
)

// imageRepository authenticates with the upload grant, bound to its own registry, or else with Docker-stored credentials.
func imageRepository(name, grant string, client *http.Client) (*remote.Repository, error) {
	var credential auth.CredentialFunc
	if grant != "" {
		registry, _, _ := strings.Cut(name, "/")
		credential = auth.StaticCredential(registry, auth.Credential{Username: protocol.UploadUsername, Password: grant})
	}
	return ociimage.NewRepository(name, credential, client)
}

func adaptStdio(ctx context.Context, repository *remote.Repository, image ocispec.Descriptor, origin string) (ocispec.Descriptor, error) {
	options := ociimage.AdaptOptions{
		Origin: origin, Source: repository.Reference.String() + "@" + image.Digest.String(), CheckedLayers: &checkedLayers, Bridges: bridges,
	}
	return ociimage.Rewrite(ctx, repository, image, func(config *ociimage.Image) error {
		return ociimage.AdaptRuntime(ctx, repository, config, options)
	})
}

type buildOptions struct {
	manager    *Client
	host       protocol.Host
	build      *buildSession
	Env        []string
	HTTPClient *http.Client
	output     *progressOutput
}

func shipApps(ctx context.Context, manifest manifestSpec, upload *imageUpload, options buildOptions) (manifestSpec, error) {
	manifest.Apps = slices.Clone(manifest.Apps)
	group, ctx := errgroup.WithContext(ctx)
	for i := range manifest.Apps {
		app := &manifest.Apps[i]
		if app.Path != "" || app.resolved.Remote != nil {
			continue
		}
		group.Go(func() error {
			defer options.output.measure(app.Name, "build and upload")()
			if _, fromRegistry := app.source.(typegen.Registry); fromRegistry && app.resolved.pkg.RegistryType != "oci" {
				build, err := importRegistryBuild(ctx, options.manager, options.host, *app)
				app.resolved.Image, app.resolved.Port = build.Image, build.Runtime.Port
				return err
			}
			var err error
			app.resolved.Image, err = upload.push(ctx, *app, options, func(repository *remote.Repository, _ protocol.UploadGrant) (ocispec.Descriptor, error) {
				source, err := ociimage.SourceRepository(app.resolved.Image, upload.client)
				if err != nil {
					return ocispec.Descriptor{}, fmt.Errorf("import %s: %w", app.Name, err)
				}
				image, err := ociimage.Copy(ctx, source, repository, app.resolved.Image)
				if err != nil {
					return image, fmt.Errorf("import %s: %w", app.Name, err)
				}
				if app.resolved.isStdio() {
					if image, err = adaptStdio(ctx, repository, image, options.manager.origin); err != nil {
						return image, fmt.Errorf("adapt stdio app %s: %w", app.Name, err)
					}
				}
				return image, nil
			})
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return manifestSpec{}, err
	}
	return manifest, nil
}

func importRegistryBuild(ctx context.Context, manager *Client, host protocol.Host, app manifestApp) (protocol.ResolvedAppBuild, error) {
	var build protocol.ResolvedAppBuild
	var imported protocol.Import
	pkg := app.resolved.pkg
	registry := protocol.RegistrySource{
		RegistryRef: protocol.RegistryRef(app.source.(typegen.Registry)),
		Package:     &protocol.PackageSelection{RegistryType: pkg.RegistryType, Identifier: pkg.Identifier},
	}
	err := manager.Call(ctx, host, protocol.ToolImportRegistryPackage, protocol.ImportRegistryPackageRequest{App: app.Name, Registry: registry}, &imported)
	if err == nil {
		err = wait.PollUntilContextCancel(ctx, workflowPoll, true, func(ctx context.Context) (bool, error) {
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
	if err := manager.Call(ctx, host, protocol.ToolResolveAppBuild, *imported.Build, &build); err != nil {
		return build, err
	}
	if len(build.UnsupportedReasons) != 0 {
		return build, errors.New(strings.Join(build.UnsupportedReasons, "; "))
	}
	return build, nil
}

func buildSources(ctx context.Context, manifest manifestSpec, upload *imageUpload, options buildOptions) (manifestSpec, error) {
	manifest.Apps = slices.Clone(manifest.Apps)
	group, ctx := errgroup.WithContext(ctx)
	for i := range manifest.Apps {
		app := &manifest.Apps[i]
		if app.Path == "" {
			continue
		}
		if options.host == protocol.DevHost {
			if _, err := sourceAppEntry(*app, app.resolved.types.root); err != nil {
				return manifestSpec{}, err
			}
			app.resolved.Port, app.resolved.Source = 0, true
			continue
		}
		group.Go(func() error {
			defer options.output.measure(app.Name, "build and upload")()
			var err error
			app.resolved.Image, err = buildSource(ctx, *app, upload, options)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return manifestSpec{}, err
	}
	return manifest, nil
}

func (u *imageUpload) push(
	ctx context.Context, app manifestApp, options buildOptions, image func(*remote.Repository, protocol.UploadGrant) (ocispec.Descriptor, error),
) (string, error) {
	var reference string
	err := u.repository(ctx, app.Name, func(repository *remote.Repository, grant protocol.UploadGrant) error {
		pushed, err := image(repository, grant)
		if err != nil {
			return err
		}
		if options.host == protocol.AdminHost && grant.Grant != "" {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			if _, err = appartifact.Publish(ctx, repository, pushed, mcpregistry.BuildRecord(app.resolved.App, app.resolved.descriptor), options.host); err != nil {
				return err
			}
		}
		reference = repository.Reference.String() + "@" + pushed.Digest.String()
		return nil
	})
	return reference, err
}

func validateUploadGrant(grant protocol.UploadGrant, manifest manifestSpec) error {
	if !protocol.ValidRegistryHost(grant.Registry) {
		return errors.New("upload grant has an invalid registry")
	}
	if grant.Grant != "" && !validToken(grant.Grant) {
		return errors.New("upload grant is invalid")
	}
	if i := slices.IndexFunc(manifest.Apps, func(app manifestApp) bool { return !protocol.ValidRepository(grant.Repositories[app.Name]) }); i >= 0 {
		return fmt.Errorf("upload grant has an invalid repository for %s", manifest.Apps[i].Name)
	}
	return nil
}

func newImageUpload(options buildOptions, manifest manifestSpec) *imageUpload {
	return &imageUpload{client: options.HTTPClient, load: func(ctx context.Context) (protocol.UploadGrant, error) {
		grant, err := imageDestination(ctx, options.manager, options.host, manifest)
		if err == nil {
			err = validateUploadGrant(grant, manifest)
		}
		return grant, err
	}}
}

type imageUpload struct {
	mu           sync.Mutex
	client       *http.Client
	load         func(context.Context) (protocol.UploadGrant, error)
	grant        protocol.UploadGrant
	renewed      bool
	repositories sync.Map
}

func (u *imageUpload) destination(ctx context.Context, rejected string) (protocol.UploadGrant, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.grant.Registry == "" || rejected != "" && rejected == u.grant.Grant && !u.renewed {
		grant, err := u.load(ctx)
		if err != nil {
			return protocol.UploadGrant{}, err
		}
		if u.grant.Registry != "" {
			if grant.Registry != u.grant.Registry || !maps.Equal(grant.Repositories, u.grant.Repositories) {
				return protocol.UploadGrant{}, errors.New("upload destination changed during renewal")
			}
			u.renewed = true
		}
		u.grant = grant
	}
	return u.grant, nil
}

func (u *imageUpload) repository(ctx context.Context, app string, operation func(*remote.Repository, protocol.UploadGrant) error) error {
	attempt := func(grant protocol.UploadGrant) error {
		name := grant.Registry + "/" + grant.Repositories[app]
		key := name + " " + grant.Grant
		repository, ok := u.repositories.Load(key)
		if !ok {
			created, err := imageRepository(name, grant.Grant, u.client)
			if err != nil {
				return err
			}
			repository, _ = u.repositories.LoadOrStore(key, created)
		}
		return operation(repository.(*remote.Repository), grant)
	}
	grant, err := u.destination(ctx, "")
	if err != nil {
		return err
	}
	err = attempt(grant)
	if response, ok := errors.AsType[*errcode.ErrorResponse](err); grant.Grant != "" && ok &&
		slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden}, response.StatusCode) {
		if grant, err = u.destination(ctx, grant.Grant); err == nil {
			err = attempt(grant)
		}
	}
	return err
}

const buildSessionSeconds = 60 * 60

var contractRunners = map[string]string{"typescript": "node", "python": ".venv/bin/python"}

type sourceBuild struct {
	name, root, entry string
	recipe            recipe.Recipe
}

func (s sourceBuild) plan(prepare [][]string) runtimecontract.Plan {
	return runtimecontract.Plan{Install: runtimecontract.Install{Commands: s.recipe.Deploy.Install}, Prepare: prepare}
}

type buildSession struct {
	manager *Client
	output  *progressOutput
	session protocol.SessionResponse
	sources map[string]sourceBuild
}

func (b *buildSession) start(ctx context.Context, apps []*manifestApp, dependencies []protocol.App) error {
	if len(apps)+len(dependencies) == 0 {
		return nil
	}
	b.sources = map[string]sourceBuild{}
	var request protocol.AppsRequest
	for _, app := range apps {
		if b.manager.info.ImageRepositoryPrefix != "" {
			return fmt.Errorf("%s: holon deploy builds source apps in the installation's registry, which this installation turns off; ship it as an image: app", app.Name)
		}
		root := app.resolved.types.root
		entry, err := sourceAppEntry(*app, root)
		if err != nil {
			return err
		}
		steps, err := recipe.Read(os.DirFS(root))
		if err != nil {
			return fmt.Errorf("%s: %w; ship it as an image: app", app.Name, err)
		}
		b.sources[app.Path] = sourceBuild{name: app.Name, root: root, entry: entry, recipe: steps}
		request.Apps = append(request.Apps, protocol.App{
			Name: app.Name, Source: true, Access: &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{}}},
		})
	}
	for _, app := range dependencies {
		app.Requires, app.MayAct = nil, nil
		request.Apps = append(request.Apps, app)
	}
	request.TTLSeconds = new(int64(buildSessionSeconds))
	created := b.output.measure("build session", "create")
	err := b.manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, request, &b.session)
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
	source := b.sources[args[0]]
	defer b.output.measure(source.name, "contract")()
	tooling := filepath.Join(source.root, ".holon", "tooling")
	if err := os.CopyFS(tooling, os.DirFS(filepath.Join(toolingDir, language))); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tooling) }()
	command := slices.Concat([]string{contractRunners[language]}, typegen.RunnerCommand(language, path.Join(".holon", "tooling")), []string{"."}, args[1:])
	reply, err := b.build(ctx, source.name, source.root, source.plan(nil), runtimecontract.Build{Run: command})
	if err != nil {
		return err
	}
	if reply.Ran.ExitCode != 0 {
		return &typegen.RunnerError{Status: reply.Ran.ExitCode, Stderr: reply.Ran.Stderr}
	}
	_, err = io.WriteString(stdout, reply.Ran.Stdout)
	return err
}

func (b *buildSession) build(ctx context.Context, app, root string, plan runtimecontract.Plan, build runtimecontract.Build) (runtimecontract.BuildReply, error) {
	if err := errors.Join(writeHolonFile(root, runtimecontract.PlanFile, plan), writeHolonFile(root, runtimecontract.BuildFile, build)); err != nil {
		return runtimecontract.BuildReply{}, err
	}
	_, file, err := packOverlay(ctx, root)
	if err != nil {
		return runtimecontract.BuildReply{}, err
	}
	defer func() { _ = os.Remove(file) }()
	var reply runtimecontract.BuildReply
	if err = b.manager.postOverlay(ctx, b.session.Name, app, "build", file, &reply); err == nil {
		return reply, nil
	}
	if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
		return reply, fmt.Errorf("build %s: %s\n%s", app, failure.Message, strings.TrimSpace(failure.Output))
	}
	return reply, fmt.Errorf("build %s: %w", app, err)
}

func buildSource(ctx context.Context, app manifestApp, upload *imageUpload, options buildOptions) (string, error) {
	source, p := options.build.sources[app.Path], app.resolved.types
	if err := p.prepared.WriteClients(app.Name, p.root); err != nil {
		return "", err
	}
	build := runtimecontract.Build{Freeze: &source.recipe.Deploy.Freeze}
	if checked, language, ok := p.prepared.CheckEntry(app.Name); ok {
		_, statErr := os.Stat(filepath.Join(p.root, "tsconfig.json"))
		flags, err := typegen.CheckFlags(language, checked, statErr == nil, "/dev/null")
		if err != nil {
			return "", err
		}
		prefix := []string{"node_modules/.bin/tsc"}
		if language == "python" {
			prefix = []string{"uv", "run", "--no-sync", "--with", "mypy==2.4.0", "python"}
		}
		build.Run = append(prefix, flags...)
	}
	built := options.output.measure(app.Name, "build")
	reply, err := options.build.build(ctx, app.Name, p.root, source.plan(source.recipe.Deploy.Build), build)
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
	return upload.push(ctx, app, options, func(repository *remote.Repository, grant protocol.UploadGrant) (ocispec.Descriptor, error) {
		development, err := remote.NewRepository(grant.Registry + "/" + protocol.BaseRepository)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		development.Client = repository.Client
		ctx := auth.AppendRepositoryScope(ctx, repository.Reference, auth.ActionPull, auth.ActionPush)
		ctx = auth.AppendRepositoryScope(ctx, development.Reference, auth.ActionPull)
		manifest, err := assembleImage(ctx, repository, development, frozen, slices.Concat(source.recipe.Serve, []string{source.entry}), sourceLabels(app))
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		entries, annotations := []ocispec.Descriptor{manifest}, map[string]string{}
		if p.metadata != nil {
			metadata, ownDigest, err := pushTypeMetadata(ctx, repository, p.metadata, p.prepared.Documents())
			if err != nil {
				return ocispec.Descriptor{}, err
			}
			entries, annotations[ociimage.DigestAnnotation] = append(entries, metadata), ownDigest
		}
		return oras.PushBytes(ctx, repository, ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", entries, annotations))
	})
}

func assembleImage(ctx context.Context, repository, development *remote.Repository, frozen digest.Digest, start []string, labels map[string]string) (ocispec.Descriptor, error) {
	var frozenManifest ocispec.Manifest
	if err := ociimage.FetchReferenceJSON(ctx, repository, frozen.String(), &frozenManifest); err != nil {
		return ocispec.Descriptor{}, err
	}
	base, err := digest.Parse(frozenManifest.Annotations[ocispec.AnnotationBaseImageDigest])
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("the image the build pushed has no %s annotation naming its base image", ocispec.AnnotationBaseImageDigest)
	}
	var frozenConfig ocispec.Image
	if err := ociimage.FetchJSON(ctx, repository, frozenManifest.Config, &frozenConfig); err != nil {
		return ocispec.Descriptor{}, err
	}
	named := development.Reference
	named.Reference = base.String()
	missing := fmt.Errorf("the registry does not hold the development image %s yet; it is copied there after each upgrade, so deploy again in a minute", named)
	var index ocispec.Index
	if err := ociimage.FetchReferenceJSON(ctx, development, named.Reference, &index); errors.Is(err, errdef.ErrNotFound) {
		return ocispec.Descriptor{}, missing
	} else if err != nil {
		return ocispec.Descriptor{}, err
	}
	i := slices.IndexFunc(index.Manifests, func(child ocispec.Descriptor) bool {
		return child.Platform != nil && child.Platform.OS == frozenConfig.OS && child.Platform.Architecture == frozenConfig.Architecture
	})
	if i < 0 {
		return ocispec.Descriptor{}, fmt.Errorf("the development image has no %s/%s image", frozenConfig.OS, frozenConfig.Architecture)
	}
	child := index.Manifests[i]
	assembled, err := ociimage.Edit(ctx, development, repository, child, func(image *ociimage.Image) error {
		mounts, mountCtx := errgroup.WithContext(ctx)
		for _, layer := range image.Layers {
			mounts.Go(func() error {
				return repository.Mount(mountCtx, layer, development.Reference.Repository, func() (io.ReadCloser, error) { return nil, missing })
			})
		}
		if image.Config == nil {
			image.Config = &ociimage.ImageConfig{}
		}
		production := []string{"HOME=/tmp", "NODE_ENV=production", "PYTHONUNBUFFERED=1"}
		env := slices.DeleteFunc(slices.Clone(image.Config.Env), func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			return slices.ContainsFunc(production, func(v string) bool { return strings.HasPrefix(v, name+"=") })
		})
		merged := map[string]string{}
		maps.Copy(merged, image.Config.Labels)
		maps.Copy(merged, labels)
		image.Config.Entrypoint, image.Config.Cmd, image.Config.WorkingDir = start, nil, frozenConfig.Config.WorkingDir
		image.Config.Env, image.Config.Labels = append(env, production...), merged
		for i, layer := range frozenManifest.Layers {
			image.AppendLayer(layer, frozenConfig.RootFS.DiffIDs[i], appartifact.FrozenBy)
		}
		return mounts.Wait()
	})
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	assembled.Platform = child.Platform
	return assembled, nil
}

func sourceLabels(app manifestApp) map[string]string {
	if d := app.resolved.descriptor; d != nil {
		return map[string]string{
			"io.modelcontextprotocol.server.name": d.Name, ocispec.AnnotationTitle: cmp.Or(d.Title, d.Name),
			ocispec.AnnotationVersion: d.Version, ocispec.AnnotationDescription: d.Description,
			ocispec.AnnotationURL: d.WebsiteURL, ocispec.AnnotationSource: d.Repository.URL,
		}
	}
	return nil
}
