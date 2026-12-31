package installation

import (
	"cmp"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/recipe"
)

//go:embed bridge-payloads/*
var bridgePayloads embed.FS

var (
	bridges, _    = fs.Sub(bridgePayloads, "bridge-payloads")
	checkedLayers sync.Map
)

type manifestSpec struct {
	Origin            string
	Apps              []manifestApp
	discovered        []manifest.App
	file              string
	baseDir           string
	discovers         bool
	startDir          string // where the search for file began; empty if a file was named
	watchManifestDirs []string
	defaultApp        string
	implicitApps      bool
	sources           []manifestApp
	read              map[string]string // the digest of the source that each app declared itself from
}

type resolvedApp struct {
	protocol.App
	pkg        *protocol.RegistrySource
	descriptor *mcpregistry.Descriptor
	stdio      bool
	document   *typegen.Document
	expects    map[string]*typegen.Metadata
}

type manifestApp struct {
	manifest.App
	registry *protocol.RegistryRef
	remote   string
	resolved resolvedApp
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

func manifestApps(apps []manifest.App) []manifestApp {
	converted := make([]manifestApp, len(apps))
	for i, app := range apps {
		converted[i] = manifestApp{App: app}
	}
	return converted
}

func (p *manifestSpec) discover(names []string) error {
	if len(p.Apps) != 0 {
		return nil
	}
	discovered, err := manifest.DiscoverApps(p.baseDir)
	if err != nil {
		if len(names) == 0 || slices.ContainsFunc(names, func(name string) bool {
			return !slices.ContainsFunc(p.sources, func(app manifestApp) bool { return app.Name == name })
		}) {
			return err
		}
		return nil
	}
	p.discovered = discovered
	switch {
	case len(names)+len(p.discovered)+len(p.sources) != 0:
		return nil
	case p.file != "":
		return fmt.Errorf("%s: %w", p.file, manifest.ErrNoApps)
	}
	return fmt.Errorf("%w, or name one as APP=SOURCE", manifest.ErrNoApps)
}

func (p *manifestSpec) selectApps(args []string) ([]string, error) {
	var names []string
	for _, arg := range args {
		source, err := typegen.ParseSource(arg)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", arg, err)
		}
		if source.Alias == "" {
			names = append(names, arg)
			continue
		}
		if slices.ContainsFunc(slices.Concat(p.Apps, p.sources), func(app manifestApp) bool { return app.Name == source.Alias }) {
			return nil, fmt.Errorf("app %s is declared twice", source.Alias)
		}
		app := manifestApp{Name: source.Alias}
		switch server := source.Server.(type) {
		case typegen.Path:
			app.Path, app.Entry = typegen.SplitSource(server.Dir)
		case typegen.Registry:
			app.registry = new(protocol.RegistryRef(server))
		case typegen.Endpoint:
			app.remote = string(server)
		case typegen.OpenAPI:
			return nil, fmt.Errorf("%s: an OpenAPI document is a source of types only (holon types generate -s)", arg)
		}
		p.sources, names = append(p.sources, app), append(names, app.Name)
	}
	if err := p.discover(names); err != nil {
		return nil, err
	}
	if p.implicitApps = len(args) == 0; p.implicitApps && p.defaultApp != "" {
		names = []string{p.defaultApp}
	}
	for _, name := range names {
		if _, err := p.app(name); err != nil {
			return nil, err
		}
	}
	return names, nil
}

func (p manifestSpec) app(name string) (manifestApp, error) {
	if !protocol.ValidAppName(name) {
		return manifestApp{}, fmt.Errorf("invalid app name %q", name)
	}
	apps := p.all()
	if i := slices.IndexFunc(apps, func(app manifestApp) bool { return app.Name == name }); i >= 0 {
		return apps[i], nil
	}
	return manifestApp{}, fmt.Errorf("unknown app %q", name)
}

// all lists the apps of the project. The first with a name is the one that has it.
func (p manifestSpec) all() []manifestApp {
	return slices.Concat(p.Apps, p.sources, manifestApps(p.discovered))
}

// declaration is what an app declares from the source that digest names.
type declaration struct {
	*mcpregistry.Descriptor
	digest string
}

// describe returns what reads the declaration of a source app of manifest. Holon starts the app, in the pod that builds it, so
// that this machine needs neither its toolchain nor its dependencies.
func (o buildOptions) describe(manifest manifestSpec) func(context.Context, manifestApp) (declaration, error) {
	siblings, sources := map[string]typegen.Path{}, map[string]manifestApp{}
	for _, app := range slices.Backward(manifest.all()) {
		if delete(siblings, app.Name); app.Path != "" {
			siblings[app.Name], sources[app.Source()] = typegen.Path{Dir: app.Source()}, app
		}
	}
	upload := &imageUpload{buildOptions: o, apps: slices.Sorted(maps.Keys(siblings)), sources: true}
	contract := func(ctx context.Context, name string) (*typegen.Document, error) {
		if app, err := manifest.app(name); err == nil {
			return o.contract(ctx, app)
		}
		document, err := o.manager.appDocument(ctx, protocol.ProductionName, name)
		if HTTPStatus(err) == http.StatusNotFound {
			err = errors.New("neither this project nor the installation has the app")
		}
		return document, err
	}
	options := typegen.Options{
		HTTPClient: o.HTTPClient, Stderr: o.output.logs(),
		Workspace: func(string) (map[string]typegen.Path, typegen.AppContract, func()) {
			return siblings, contract, func() {}
		},
	}
	return func(ctx context.Context, app manifestApp) (declared declaration, err error) {
		options := options
		options.Run = func(ctx context.Context, source string, clients []typegen.Source, methods []string) (*typegen.Served, error) {
			if source != app.Source() {
				read, err := upload.read(ctx, sources[source], clients, methods)
				return read.served, err
			}
			read, err := upload.read(ctx, app, clients, methods)
			declared.digest = read.digest
			return read.served, err
		}
		declared.Descriptor, err = typegen.Descriptor(ctx, app.Source(), options)
		return declared, err
	}
}

// contract returns the contract of an app of the project that has no source. It is stored with the app's image, or else the app
// starts in a session of its own to be read.
func (o buildOptions) contract(ctx context.Context, app manifestApp) (*typegen.Document, error) {
	o.production = false
	alone, err := resolveManifest(ctx, o, manifestSpec{Apps: []manifestApp{app}}, nil, app.Name)
	if err != nil {
		return nil, err
	}
	resolved := alone.Apps[0].resolved
	if resolved.document != nil && resolved.document.Schema != nil {
		return resolved.document, nil
	}
	if err := shipApps(ctx, alone.Apps, &imageUpload{buildOptions: o, apps: []string{app.Name}}); err != nil {
		return nil, err
	}
	documents, unread, err := inspectExternalDependencies(ctx, o, declarations(alone.Apps))
	if err = cmp.Or(err, errors.Join(unread...)); err != nil {
		return nil, err
	}
	o.reads.Store(resolved.Image, documents[app.Name])
	return documents[app.Name], nil
}

func resolveManifest(ctx context.Context, options buildOptions, manifest manifestSpec, deployed []protocol.App, apps ...string) (manifestSpec, error) {
	if _, err := options.manager.bearerToken(ctx, options.manager.console); err != nil {
		return manifestSpec{}, err
	}
	if len(apps) == 0 {
		for _, app := range manifest.all() {
			apps = append(apps, app.Name)
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	var reading sync.WaitGroup
	defer reading.Wait()
	defer cancel()
	describe, reads := options.describe(manifest), map[string]func() (declaration, error){}
	for _, app := range manifest.all() {
		if app.Path != "" && reads[app.Name] == nil {
			reads[app.Name] = sync.OnceValues(func() (declaration, error) { return describe(ctx, app) })
		}
	}
	for _, name := range apps {
		if read := reads[name]; read != nil {
			reading.Go(func() { _, _ = read() })
		}
	}
	resolved, identity := manifest, options.manager.info.OAuth != nil
	resolved.Apps, resolved.read = nil, map[string]string{}
	done, roots := make(map[string]bool, len(apps)), len(apps)
	for i := 0; i < len(apps); i++ {
		name := apps[i]
		held := slices.IndexFunc(deployed, func(a protocol.App) bool { return !a.Inherited && a.Name == name })
		if done[name] || i >= roots && held >= 0 && options.production {
			continue
		}
		app, err := manifest.app(name)
		if err != nil {
			if i >= roots || slices.Contains(apps[roots:], name) {
				continue
			}
			return manifestSpec{}, err
		}
		var stored protocol.App
		if held >= 0 {
			stored = deployed[held]
		}
		app.resolved = resolvedApp{Name: app.Name, Mount: app.Mount, Image: app.Image, Access: stored.Access, Registries: stored.Registries}
		if app.remote != "" {
			app.resolved.Remote = &protocol.Remote{URL: app.remote}
		}
		if app.resolved.Access == nil {
			app.resolved.Access = &protocol.AppAccess{Server: &protocol.AccessRule{}}
			if identity {
				app.resolved.Access.Server.OAuth = &protocol.OAuthRequirement{}
			}
		}
		switch {
		case app.Path != "":
			if info, statErr := os.Stat(app.Path); statErr != nil {
				return manifestSpec{}, fmt.Errorf("%s path: %w", app.Name, statErr)
			} else if !info.IsDir() {
				return manifestSpec{}, fmt.Errorf("%s path must be a directory", app.Name)
			}
			if err := checkSourceEntry(app, app.Path); err != nil {
				return manifestSpec{}, err
			}
			var read declaration
			read, err = reads[name]()
			app.resolved.descriptor, resolved.read[name] = read.Descriptor, read.digest
		case app.Descriptor != "":
			app.resolved.descriptor, err = mcpregistry.ReadDescriptor(app.Descriptor)
		case app.registry != nil:
			app.resolved.descriptor, err = mcpregistry.Fetch(ctx, options.HTTPClient, *app.registry)
		}
		if err != nil {
			return manifestSpec{}, fmt.Errorf("%s: %w", app.Name, err)
		}
		if d := app.resolved.descriptor; d != nil {
			d.Declare(&app.resolved.BuildRuntime)
			app.resolved.WellKnown = d.WellKnown
		}
		switch {
		case app.resolved.Remote != nil:
			err = app.resolved.Remote.Validate(nil)
		case app.resolved.descriptor == nil:
			app.resolved.Port = 3000
		default:
			var pkg mcpregistry.Package
			if pkg, err = app.resolved.descriptor.ResolvePackage(&app.resolved.BuildRuntime, app.registry != nil); err == nil {
				app.resolved.stdio = pkg.Transport.Type == "stdio"
				if app.registry != nil {
					if pkg.RegistryType == "oci" {
						app.resolved.Image = pkg.Identifier
					} else {
						app.resolved.pkg = &protocol.RegistrySource{RegistryRef: *app.registry, Package: &protocol.PackageSelection{RegistryType: pkg.RegistryType, Identifier: pkg.Identifier}}
					}
				}
			}
		}
		if err != nil {
			return manifestSpec{}, fmt.Errorf("%s: %w", name, err)
		}
		resolved.Apps, done[name], apps = append(resolved.Apps, app), true, slices.Concat(apps, app.uses())
	}
	slices.SortFunc(resolved.Apps, func(a, b manifestApp) int { return strings.Compare(a.Name, b.Name) })
	declared := declarations(resolved.Apps)
	if err := cmp.Or(protocol.ValidateAppMounts(declared), protocol.AccessPolicy(declared, identity)); err != nil {
		return manifestSpec{}, err
	}
	for _, name := range installedApps(resolved.Apps) {
		outside := protocol.App{Name: name}
		if i := slices.IndexFunc(deployed, func(d protocol.App) bool { return d.Name == name }); i >= 0 {
			outside.Remote = deployed[i].Remote
		}
		declared = append(declared, outside)
	}
	if problems := protocol.Dependencies(declared); len(problems) != 0 {
		return manifestSpec{}, errors.New(strings.Join(problems, "; "))
	}
	for i := range resolved.Apps {
		if app := &resolved.Apps[i]; app.resolved.Image != "" {
			var err error
			if app.resolved.Image, app.resolved.document, app.resolved.expects, err = imageExpectations(ctx, app.resolved.Image, options); err != nil {
				return manifestSpec{}, err
			}
			if read, ok := options.reads.Load(app.resolved.Image); ok {
				app.resolved.document = read.(*typegen.Document)
			}
		}
	}
	return resolved, nil
}

func (app manifestApp) declared() []string {
	return slices.Concat(app.resolved.Requires, app.resolved.Bindings)
}

func (app manifestApp) uses() []string {
	names := slices.AppendSeq(app.declared(), maps.Keys(app.resolved.expects))
	slices.Sort(names)
	return slices.Compact(names)
}

func installedApps(apps []manifestApp) (names []string) {
	for _, app := range apps {
		for _, name := range app.uses() {
			if !slices.Contains(names, name) && !slices.ContainsFunc(apps, func(a manifestApp) bool { return a.Name == name }) {
				names = append(names, name)
			}
		}
	}
	return names
}

func declarations(apps []manifestApp) []protocol.App {
	out := make([]protocol.App, len(apps))
	for i, app := range apps {
		out[i] = app.resolved.App
	}
	return out
}

func marshalJSONSchema(s *jsonschema.Schema, id, title, desc string) ([]byte, error) {
	s.ID, s.Schema, s.Title, s.Description = id, "https://json-schema.org/draft/2020-12/schema", title, desc
	return json.MarshalIndent(s, "", "  ")
}

func ProjectJSONSchema() ([]byte, error) {
	s, err := jsonschema.For[manifest.Spec](nil)
	if err != nil {
		return nil, err
	}
	apps := s.Properties["apps"]
	apps.Type, apps.Types = "array", nil
	apps.Items.Description = "Declare exactly one source: path or image."
	return marshalJSONSchema(s, "https://holon.sh/schema/v1/project.schema.json", "Holon project manifest",
		"Field reference for holon.yaml. Declare origin, apps, or both; without apps, they are the app in the project's folder or those in the folders in it. The CLI validates source choices, app names, paths, and references.")
}

func ServerJSONSchema() ([]byte, error) {
	type (
		delegation struct {
			MayAct bool `json:"mayAct,omitempty" jsonschema:"Whether the required app may act for this server: a call it makes as this server counts as this server's own, for a person who lets this server act for them."`
		}
		registryRequirement struct {
			Name     string `json:"name" jsonschema:"MCP Registry server identity in namespace/name form."`
			Version  string `json:"version" jsonschema:"Exact server version; ranges and latest are unsupported."`
			Registry string `json:"registry,omitempty" jsonschema:"Registry URL; defaults to https://registry.modelcontextprotocol.io."`
			delegation
		}
		endpointRequirement struct {
			URL string `json:"url" jsonschema:"URL of a running MCP server."`
			delegation
		}
		egressDestination struct {
			Host  string  `json:"host" jsonschema:"Exact DNS hostname or public IP address; {NAME} stands for a non-secret input."`
			Ports []int32 `json:"ports" jsonschema:"Nonempty list of TCP ports from 1 to 65535."`
		}
		document struct {
			Meta struct {
				Publisher struct {
					Holon mcpregistry.HolonMetadata `json:"sh.holon,omitempty"`
				} `json:"io.modelcontextprotocol.registry/publisher-provided,omitempty"`
			} `json:"_meta,omitempty"`
		}
	)
	del, delErr := jsonschema.For[delegation](nil)
	reg, regErr := jsonschema.For[registryRequirement](nil)
	ep, epErr := jsonschema.For[endpointRequirement](nil)
	dest, destErr := jsonschema.For[egressDestination](nil)
	if err := cmp.Or(delErr, regErr, epErr, destErr); err != nil {
		return nil, err
	}
	ep.Properties["url"].Format = "uri"
	ports := dest.Properties["ports"]
	ports.Type, ports.Types, ports.MinItems = "array", nil, new(1)
	ports.Items.Minimum, ports.Items.Maximum = new(1.0), new(65535.0)
	s, err := jsonschema.For[document](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[mcpregistry.Requirement](): {OneOf: []*jsonschema.Schema{del, reg, ep}},
		reflect.TypeFor[protocol.Egress]():         {Type: "array", Items: dest},
	}})
	if err != nil {
		return nil, err
	}
	meta := s.Properties["_meta"]
	pub := meta.Properties[mcpregistry.PublisherMetadata]
	s.AdditionalProperties, meta.AdditionalProperties, pub.AdditionalProperties = nil, nil, nil
	holon := pub.Properties["sh.holon"]
	holon.Properties["requires"].Type, holon.Properties["requires"].Types = "", []string{"object", "null"}
	for _, item := range []struct {
		field            string
		maxItems, maxLen int
		pattern          string
	}{
		{"bindings", 64, 49, "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"},
		{"wellKnown", 16, 128, "^[a-z0-9]([-._a-z0-9]*[a-z0-9])?$"},
	} {
		p := holon.Properties[item.field]
		p.Type, p.Types, p.MaxItems, p.UniqueItems = "array", nil, new(item.maxItems), true
		p.Items.MaxLength, p.Items.Pattern = new(item.maxLen), item.pattern
	}
	return marshalJSONSchema(s, "https://holon.sh/schema/v1/server.schema.json", "Holon server metadata",
		"Holon publisher metadata in server.json. Standard descriptor fields are defined by the MCP Registry specification.")
}

type buildOptions struct {
	manager    *Client
	production bool
	HTTPClient *http.Client
	output     *progressOutput
	reads      *sync.Map // what Holon read from each source, by the request for it, and from each image
}

func lockSources(manifest manifestSpec) (func(), error) {
	var consumers []typegen.Consumer
	for _, app := range manifest.Apps {
		if app.Path != "" {
			consumers = append(consumers, typegen.Consumer{Name: app.Name, Dir: app.Path, Descriptor: app.resolved.descriptor})
		}
	}
	return typegen.AcquireLocks(consumers)
}

func uploadManifest(ctx context.Context, resolved manifestSpec, deployed []protocol.App, options buildOptions) (_ protocol.AppsRequest, err error) {
	apps := slices.Clone(resolved.Apps)
	names := make([]string, len(apps))
	for i, app := range apps {
		names[i] = app.Name
	}
	upload := &imageUpload{buildOptions: options, apps: names}
	if err := shipApps(ctx, apps, upload); err != nil {
		return protocol.AppsRequest{}, err
	}
	if options.production {
		if err := deploySources(ctx, apps, resolved.read, deployed, upload); err != nil {
			return protocol.AppsRequest{}, err
		}
	} else {
		for i := range apps {
			app := &apps[i]
			if app.Path == "" {
				continue
			}
			steps, err := recipe.Read(os.DirFS(app.Path), app.Entry, recipe.Development)
			if err != nil {
				return protocol.AppsRequest{}, fmt.Errorf("%s: %w", app.Name, err)
			}
			app.resolved.Port, app.resolved.Source, app.resolved.Toolchain = 0, true, steps.Toolchain
		}
	}
	return protocol.AppsRequest{RequestID: strings.ToLower(rand.Text()), Apps: declarations(apps)}, nil
}

func checkExpectations(apps []manifestApp, published map[string]*typegen.Metadata) error {
	for _, app := range apps {
		for _, name := range slices.Sorted(maps.Keys(app.resolved.expects)) {
			if published[name] == nil {
				continue
			}
			if changes := typegen.Changes(app.resolved.expects[name], published[name]); len(changes) != 0 {
				return fmt.Errorf("%s has changed the typed contract expected by %s (%s); rebuild and publish the caller", name, app.Name, strings.Join(changes, ", "))
			}
		}
	}
	return nil
}

func shipApps(ctx context.Context, apps []manifestApp, upload *imageUpload) error {
	group, ctx := errgroup.WithContext(ctx)
	for i := range apps {
		app := &apps[i]
		if app.Path != "" || app.resolved.Remote != nil {
			continue
		}
		group.Go(func() error {
			defer upload.output.measure(app.Name, "build and upload")()
			if app.resolved.pkg != nil {
				build, err := importRegistryBuild(ctx, upload.manager, *app)
				app.resolved.Image, app.resolved.Port = build.Image, build.Runtime.Port
				return err
			}
			var err error
			app.resolved.Image, err = upload.push(ctx, *app, func(repository *remote.Repository) (ocispec.Descriptor, error) {
				source, err := typegen.ImageRepository(app.resolved.Image, upload.HTTPClient)
				var image ocispec.Descriptor
				if err == nil {
					image, err = ociimage.Copy(ctx, source, repository, app.resolved.Image)
				}
				if err != nil {
					return image, fmt.Errorf("import %s: %w", app.Name, err)
				}
				if app.resolved.stdio {
					opts := ociimage.AdaptOptions{Origin: upload.manager.baseURL, CheckedLayers: &checkedLayers, Bridges: bridges}
					image, err = ociimage.Rewrite(ctx, repository, image, func(c *ociimage.Image) error {
						return ociimage.AdaptRuntime(ctx, repository, c, opts)
					})
					if err != nil {
						return image, fmt.Errorf("adapt stdio app %s: %w", app.Name, err)
					}
				}
				return image, nil
			})
			return err
		})
	}
	return group.Wait()
}

type imageUpload struct {
	buildOptions
	apps    []string
	sources bool // to the installation's own registry, even if its images go to another
	mu      sync.Mutex
	grant   protocol.UploadGrant
	renewed bool
}

func (u *imageUpload) push(ctx context.Context, app manifestApp, image func(*remote.Repository) (ocispec.Descriptor, error)) (string, error) {
	var reference string
	err := u.repository(ctx, app.Name, func(repository *remote.Repository, grant protocol.UploadGrant) error {
		pushed, err := image(repository)
		if err != nil {
			return err
		}
		if u.production && grant.Grant != "" {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			if _, err = appartifact.Publish(ctx, repository, pushed, mcpregistry.BuildRecord(app.resolved.App, app.resolved.descriptor)); err != nil {
				return err
			}
		}
		reference = repository.Reference.String() + "@" + pushed.Digest.String()
		return nil
	})
	return reference, err
}

func (u *imageUpload) destination(ctx context.Context, app, rejected string) (*remote.Repository, protocol.UploadGrant, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.grant.Registry == "" || rejected != "" && rejected == u.grant.Grant && !u.renewed {
		var grant protocol.UploadGrant
		var err error
		if prefix := u.manager.info.ImageRepositoryPrefix; prefix != "" && !u.sources {
			registry, repository, _ := strings.Cut(prefix, "/")
			repositories := make(map[string]string, len(u.apps))
			for _, name := range u.apps {
				repositories[name] = repository + "/" + name
			}
			grant = protocol.UploadGrant{Registry: registry, Repositories: repositories}
		} else {
			err = u.manager.Call(ctx, protocol.ToolUploadGrant, protocol.UploadRequest{Apps: u.apps}, &grant)
		}
		if err == nil {
			registry, parseErr := url.Parse("//" + grant.Registry)
			switch {
			case parseErr != nil || registry.Host != grant.Registry || registry.Hostname() == "" ||
				len(grant.Registry) > 253 || strings.TrimSpace(grant.Registry) != grant.Registry:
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
		u.grant = grant
	}
	var credential auth.CredentialFunc
	if u.grant.Grant != "" {
		credential = auth.StaticCredential(u.grant.Registry, auth.Credential{Username: protocol.UploadUsername, Password: u.grant.Grant})
	}
	repo, err := typegen.Repository(u.grant.Registry+"/"+u.grant.Repositories[app], u.HTTPClient, credential)
	return repo, u.grant, err
}

func (u *imageUpload) repository(ctx context.Context, app string, operation func(*remote.Repository, protocol.UploadGrant) error) error {
	repository, grant, err := u.destination(ctx, app, "")
	if err != nil {
		return err
	}
	err = operation(repository, grant)
	if response, ok := errors.AsType[*errcode.ErrorResponse](err); grant.Grant != "" && ok &&
		slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden}, response.StatusCode) {
		if repository, grant, err = u.destination(ctx, app, grant.Grant); err == nil {
			err = operation(repository, grant)
		}
	}
	return err
}

func importRegistryBuild(ctx context.Context, manager *Client, app manifestApp) (protocol.ResolvedAppBuild, error) {
	var build protocol.ResolvedAppBuild
	var imported protocol.Import
	err := manager.Call(ctx, protocol.ToolImportRegistryPackage, protocol.ImportRegistryPackageRequest{App: app.Name, Registry: *app.resolved.pkg}, &imported)
	if err == nil {
		err = poll(ctx, workflowPoll, func(ctx context.Context) (bool, error) {
			if err := manager.Call(ctx, protocol.ToolGetImport, protocol.GetImportRequest{ID: imported.ID}, &imported); err != nil {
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
	if err := manager.Call(ctx, protocol.ToolResolveAppBuild, *imported.Build, &build); err != nil {
		return build, err
	}
	if len(build.UnsupportedReasons) != 0 {
		return build, errors.New(strings.Join(build.UnsupportedReasons, "; "))
	}
	return build, nil
}

func imageExpectations(ctx context.Context, image string, options buildOptions) (string, *typegen.Document, map[string]*typegen.Metadata, error) {
	repository, descriptor, own, err := typegen.ImageDocument(ctx, image, options.HTTPClient)
	if err != nil {
		return "", nil, nil, err
	}
	pinned := repository.Reference.String() + "@" + descriptor.Digest.String()
	if own == nil {
		return pinned, nil, nil, nil
	}
	expects := map[string]*typegen.Metadata{}
	for alias, reference := range own.Requires {
		expected, err := typegen.FetchDocument(ctx, repository.Blobs(), reference)
		if err != nil {
			return "", nil, nil, fmt.Errorf("%s: fetch expected %s contract %s: %w", image, alias, reference, err)
		}
		expects[alias] = expected.Metadata
	}
	return pinned, own, expects, nil
}

// snapshot copies the source of app to dir, and returns its fingerprint and its recipe.
func snapshot(app manifestApp, dir string) (fingerprint string, steps recipe.Recipe, err error) {
	config, err := clientConfigDir("")
	switch {
	case err != nil:
		return "", steps, err
	case clientutil.PathInside(dir, app.Path):
		return "", steps, fmt.Errorf("%s: build metadata must be outside application source", app.Name)
	case clientutil.PathInside(filepath.Join(config, "tls"), app.Path):
		return "", steps, fmt.Errorf("build context for %s must not contain Holon's certificate authority directory", app.Name)
	}
	if fingerprint, err = typegen.SnapshotSource(app.Name, app.Path, dir); err == nil {
		err = checkSourceEntry(app, dir)
	}
	if err != nil {
		return "", steps, err
	}
	if steps, err = recipe.Read(os.DirFS(dir), app.Entry, recipe.Development); err != nil {
		err = fmt.Errorf("%w; ship it as an image: app", err)
	}
	return fingerprint, steps, err
}

func checkSourceEntry(app manifestApp, root string) error {
	if app.Entry != "" {
		return nil
	}
	entry, err := typegen.SourceEntry(root)
	if err != nil {
		return err
	}
	refused := entry == ""
	if ext := filepath.Ext(entry); !refused && (ext == ".ts" || ext == ".js") {
		pkg, err := typegen.ReadPackageJSON(root)
		if err != nil {
			return err
		}
		refused = pkg.Launches()
	}
	if refused {
		return fmt.Errorf("%s: holon dev and holon deploy run an app from its entry file (%s); name it in the app's path, or ship it as an image: app", app.Name, strings.Join(recipe.Entries, ", "))
	}
	return nil
}
