package installation

import (
	"cmp"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
	"oras.land/oras-go/v2"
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
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/holon-sh/protocol/recipe"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	dockerignoreFile    = ".dockerignore"
	buildSessionSeconds = 60 * 60
)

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
		"python":     {".venv/bin/python", []string{"uv", "run", "--no-sync", "--with", "mypy==2.4.1", "python"}},
		"go":         {"go", []string{"go"}},
	}
)

type manifestSpec struct {
	Origin            string
	Apps              []manifestApp
	discovered        []manifestApp
	file              string
	baseDir           string
	discovers         bool
	startDir          string // where the search for file began; empty if a file was named
	watchManifestDirs []string
	defaultApp        string
	implicitApps      bool
	sources           []manifestApp
}

type resolvedApp struct {
	protocol.App
	pkg        *protocol.RegistrySource
	descriptor *mcpregistry.Descriptor
	stdio      bool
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

func discoverManifestApps(dir string) ([]manifestApp, error) {
	apps, err := manifest.DiscoverApps(dir)
	return manifestApps(apps), err
}

func (p *manifestSpec) discover(names []string) error {
	if len(p.Apps) != 0 {
		return nil
	}
	discovered, err := discoverManifestApps(p.baseDir)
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
		app := manifestApp{App: manifest.App{Name: source.Alias}}
		switch server := source.Server.(type) {
		case typegen.Path:
			app.Path = server.Dir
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
	apps := slices.Concat(p.Apps, p.sources, p.discovered)
	if i := slices.IndexFunc(apps, func(app manifestApp) bool { return app.Name == name }); i >= 0 {
		return apps[i], nil
	}
	return manifestApp{}, fmt.Errorf("unknown app %q", name)
}

func resolveManifest(ctx context.Context, options buildOptions, manifest manifestSpec, deployed []protocol.App, apps ...string) (manifestSpec, error) {
	if _, err := options.manager.bearerToken(ctx, ""); err != nil {
		return manifestSpec{}, err
	}
	if len(apps) == 0 {
		for _, app := range slices.Concat(manifest.Apps, manifest.discovered, manifest.sources) {
			apps = append(apps, app.Name)
		}
	}
	resolved, identity := manifest, options.manager.info.OAuth != nil
	resolved.Apps = nil
	done, roots := make(map[string]bool, len(apps)), len(apps)
	for i := 0; i < len(apps); i++ {
		name := apps[i]
		if done[name] {
			continue
		}
		app, err := manifest.app(name)
		if err != nil {
			if i >= roots || slices.Contains(apps[roots:], name) {
				done[name] = true
				continue
			}
			return manifestSpec{}, err
		}
		var stored protocol.App
		if idx := slices.IndexFunc(deployed, func(a protocol.App) bool { return !a.Inherited && a.Name == name }); idx >= 0 {
			stored = deployed[idx]
		}
		app.resolved = resolvedApp{App: protocol.App{
			Name: app.Name, Mount: app.Mount, Image: app.Image, Access: stored.Access, Registries: stored.Registries,
		}}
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
			if app.resolved.descriptor, err = mcpregistry.ReadDescriptor(filepath.Join(app.Path, "server.json")); errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		case app.Descriptor != "":
			app.resolved.descriptor, err = mcpregistry.ReadDescriptor(app.Descriptor)
		case app.registry != nil:
			app.resolved.descriptor, err = mcpregistry.Fetch(ctx, options.HTTPClient, *app.registry)
		}
		if err != nil {
			return manifestSpec{}, fmt.Errorf("%s descriptor: %w", app.Name, err)
		}
		if d := app.resolved.descriptor; d != nil {
			d.Declare(&app.resolved.BuildRuntime)
			app.resolved.WellKnown = d.WellKnown
		}
		if app.resolved.Binding {
			app.resolved.Access = &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{}}}
		}
		if app.resolved.Remote != nil {
			err = app.resolved.Remote.Validate(nil)
		} else {
			var pkg mcpregistry.Package
			var port int
			if app.resolved.descriptor != nil && (len(app.resolved.descriptor.Packages) != 0 || app.registry != nil) {
				registryType := "oci"
				if app.registry != nil {
					registryType = ""
				}
				if pkg, err = mcpregistry.SelectPackage(app.resolved.descriptor, protocol.PackageSelection{RegistryType: registryType}); err == nil {
					port, err = pkg.Port()
				}
			}
			if err == nil && app.registry != nil {
				if pkg.RegistryType == "oci" {
					app.resolved.Image = pkg.Identifier
				} else {
					app.resolved.pkg = &protocol.RegistrySource{RegistryRef: *app.registry, Package: &protocol.PackageSelection{RegistryType: pkg.RegistryType, Identifier: pkg.Identifier}}
				}
			}
			if err == nil {
				app.resolved.stdio = pkg.Transport.Type == "stdio"
				if catalog, cErr := pkg.App(); cErr != nil {
					err = cErr
				} else {
					app.resolved.Env, app.resolved.EnvTemplates, app.resolved.Args, app.resolved.Port = catalog.Env, catalog.EnvTemplates, catalog.Args, int32(cmp.Or(port, 3000))
					err = app.resolved.Egress.Validate(app.resolved.Env)
				}
			}
		}
		if err != nil {
			return manifestSpec{}, fmt.Errorf("%s: %w", name, err)
		}
		resolved.Apps, done[name], apps = append(resolved.Apps, app), true, slices.Concat(apps, app.resolved.Requires, app.resolved.Bindings)
	}
	slices.SortFunc(resolved.Apps, func(a, b manifestApp) int { return strings.Compare(a.Name, b.Name) })
	declared := declarations(resolved.Apps)
	if err := cmp.Or(protocol.ValidateAppMounts(declared), protocol.AccessPolicy(declared, identity)); err != nil {
		return manifestSpec{}, err
	}
	declared = append(declared, externalApps(resolved.Apps, deployed, options.host == protocol.AdminHost)...)
	if problems := protocol.Dependencies(declared); len(problems) != 0 {
		return manifestSpec{}, errors.New(strings.Join(problems, "; "))
	}
	for i := range resolved.Apps {
		if app := &resolved.Apps[i]; app.resolved.Image != "" {
			var err error
			if app.resolved.Image, app.resolved.expects, err = imageExpectations(ctx, app.resolved.Image, app.resolved.Binding, options); err != nil {
				return manifestSpec{}, err
			}
		}
	}
	return resolved, nil
}

func externalApps(apps []manifestApp, deployed []protocol.App, production bool) (external []protocol.App) {
	seen := make(map[string]bool, len(apps))
	for _, app := range apps {
		seen[app.Name] = true
	}
	for _, app := range apps {
		for _, name := range slices.Concat(app.resolved.Requires, app.resolved.Bindings) {
			if seen[name] {
				continue
			}
			seen[name] = true
			binding := slices.Contains(app.resolved.Bindings, name)
			if i := slices.IndexFunc(deployed, func(d protocol.App) bool { return d.Name == name }); i >= 0 {
				binding = deployed[i].Binding
			} else if binding && production {
				continue
			}
			external = append(external, protocol.App{Name: name, Binding: binding})
		}
	}
	return external
}

func installedApps(apps []manifestApp) (names []string) {
	for _, app := range apps {
		for _, name := range app.resolved.Requires {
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
		reflect.TypeFor[protocol.Reach]():          {Type: "string", Enum: []any{protocol.ReachPerson}},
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
	host       protocol.Host
	HTTPClient *http.Client
	output     *progressOutput
}

type sourceBuild struct {
	app               *manifestApp
	root, fingerprint string
}

func snapshotApp(app manifestApp, snapDir string) (root, fp string, err error) {
	if clientutil.PathInside(snapDir, app.Path) {
		return "", "", fmt.Errorf("%s: build metadata must be outside application source", app.Name)
	}
	root = filepath.Join(snapDir, "sources", app.Name)
	if fp, err = snapshotSource(app, root); err == nil {
		if _, err = hookartifact.Discover(os.DirFS(root)); err == nil {
			err = checkSourceEntry(app, root)
		}
	}
	return root, fp, err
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

func pathAppConsumer(app manifestApp) (*typegen.Consumer, error) {
	c, err := typegen.AppConsumer(app.Name, app.Path)
	if err == nil && c != nil && c.Server.Dir != "" && c.Server.Dir != app.Path {
		err = fmt.Errorf("holon dev and holon deploy run the server entry at an app's root, and this app keeps its MCP server in %s; ship it as an image: app", c.Server.Dir)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", app.Name, err)
	}
	return c, nil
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
	parent, err := os.MkdirTemp("", "holon-types-")
	if err != nil {
		return protocol.AppsRequest{}, err
	}
	defer func() { _ = os.RemoveAll(parent) }()

	if options.host == protocol.DevHost {
		var consumers []typegen.Consumer
		for i := range apps {
			app := &apps[i]
			if app.Path == "" {
				continue
			}
			c, err := pathAppConsumer(*app)
			if err != nil {
				return protocol.AppsRequest{}, err
			}
			if c != nil {
				consumers = append(consumers, *c)
			}
			if _, _, err := snapshotApp(*app, parent); err != nil {
				return protocol.AppsRequest{}, err
			}
			app.resolved.Port, app.resolved.Source = 0, true
		}
		if err := typegen.MapClients(consumers, typegen.Options{HTTPClient: options.HTTPClient, Stderr: options.output.logs()}); err != nil {
			return protocol.AppsRequest{}, err
		}
		return protocol.AppsRequest{RequestID: strings.ToLower(rand.Text()), Apps: declarations(apps)}, nil
	}

	bs := &buildSession{upload: upload, snapDir: parent, sources: map[string]*sourceBuild{}}
	defer func() { err = errors.Join(err, bs.close(ctx)) }()
	prepared, err := prepareContracts(ctx, apps, deployed, options, "", nil, bs)
	if err != nil {
		return protocol.AppsRequest{}, err
	}
	metadata, servers := prepared.Metadata(), prepared.Servers()
	group, buildCtx := errgroup.WithContext(ctx)
	for i := range apps {
		app := &apps[i]
		if app.Path == "" {
			continue
		}
		src := bs.sources[app.Name]
		app.resolved.descriptor = cmp.Or(app.resolved.descriptor, servers[app.Name])
		meta := metadata[app.Name]
		if app.resolved.descriptor != nil && meta == nil {
			meta = &typegen.Metadata{Identity: typegen.Identity{Name: app.resolved.descriptor.Name, Version: app.resolved.descriptor.Version}}
		}
		group.Go(func() error {
			defer options.output.measure(app.Name, "build and upload")()
			var buildErr error
			app.resolved.Image, buildErr = bs.buildSource(buildCtx, src, prepared, meta)
			return buildErr
		})
	}
	if err := group.Wait(); err != nil {
		return protocol.AppsRequest{}, err
	}
	for _, src := range bs.sources {
		if fp, err := snapshotSource(*src.app, ""); err != nil {
			return protocol.AppsRequest{}, err
		} else if fp != src.fingerprint {
			return protocol.AppsRequest{}, errors.New("application source changed during preparation; discarding the superseded update")
		}
	}
	return protocol.AppsRequest{RequestID: strings.ToLower(rand.Text()), Apps: declarations(apps)}, nil
}

// prepareContracts reads contracts for a build when bs is set, and otherwise for a dev session whose apps answered with served.
func prepareContracts(ctx context.Context, apps []manifestApp, deployed []protocol.App, options buildOptions, session string, served map[string]*typegen.Served, bs *buildSession) (*typegen.Prepared, error) {
	defer options.output.measure("apps", "prepare contracts")()
	byApp, typed := map[string]typegen.Server{}, map[string]bool{}
	var consumers []typegen.Consumer
	var pathApps []*manifestApp
	typeOptions := typegen.Options{HTTPClient: options.HTTPClient, Stderr: options.output.logs()}
	for i := range apps {
		app := &apps[i]
		if app.Path == "" {
			continue
		}
		answer, ok := served[app.Name]
		if ok {
			findings, err := answer.Check(app.resolved.descriptor, app.resolved.Access.Tools)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", app.Name, err)
			}
			options.output.findings(app.Name, findings)
		}
		consumer, err := pathAppConsumer(*app)
		if err != nil {
			return nil, err
		}
		pathApps, byApp[app.Name] = append(pathApps, app), typegen.Path{Dir: app.Path, Served: answer}
		if consumer != nil {
			if bs == nil && !ok {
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
	if bs == nil {
		if err := typegen.MapClients(consumers, typeOptions); err != nil {
			return nil, err
		}
	}
	if bs != nil {
		for _, app := range pathApps {
			if options.manager.info.ImageRepositoryPrefix != "" {
				return nil, fmt.Errorf("%s: holon deploy builds source apps in the installation's registry, which this installation turns off; ship it as an image: app", app.Name)
			}
			root, fp, err := snapshotApp(*app, bs.snapDir)
			if err != nil {
				return nil, err
			}
			bs.sources[app.Name] = &sourceBuild{app: app, root: root, fingerprint: fp}
		}
	}
	var started []protocol.App
	needed := maps.Clone(typed)
	for _, app := range apps {
		if app.Path == "" && typed[app.Name] {
			started = append(started, app.resolved.App)
		}
		for name := range app.resolved.expects {
			needed[name] = true
		}
	}
	running := session
	if bs != nil {
		if err := bs.start(ctx, pathApps, started); err != nil {
			return nil, err
		}
		running, typeOptions.Run = bs.session.Name, bs.extract
	}
	unread := map[string]error{}
	readContract := func(sess, name string) error {
		doc, err := options.manager.appDocument(ctx, sess, name)
		if err != nil {
			return err
		}
		byApp[name] = doc
		return nil
	}
	for _, app := range started {
		if err := readContract(running, app.Name); err != nil {
			unread[app.Name] = err
		}
	}
	for _, name := range installedApps(apps) {
		if !needed[name] && slices.ContainsFunc(deployed, func(a protocol.App) bool { return !a.Inherited && a.Name == name }) {
			continue
		}
		if err := readContract(cmp.Or(session, protocol.ProductionName), name); HTTPStatus(err) == http.StatusNotFound {
			return nil, fmt.Errorf("%s is neither an app in this project nor on the installation; declare it in holon.yaml or add it to the installation", name)
		} else if err != nil {
			unread[name] = err
		}
	}
	var reported []error
	for _, name := range slices.Sorted(maps.Keys(unread)) {
		reported = append(reported, fmt.Errorf("%s: %w", name, unread[name]))
	}
	options.output.problem("MCP contracts", errors.Join(reported...))
	for i := range consumers {
		idx := slices.IndexFunc(apps, func(a manifestApp) bool { return a.Name == consumers[i].Name })
		for _, name := range apps[idx].resolved.Requires {
			if server, ok := byApp[name]; ok {
				consumers[i].Sources = append(consumers[i].Sources, typegen.Source{Alias: name, Server: server})
			}
		}
	}
	prepared, err := typegen.Prepare(ctx, consumers, typeOptions)
	if err != nil {
		return nil, err
	}
	metadata := prepared.Metadata()
	for name, server := range byApp {
		if doc, ok := server.(*typegen.Document); ok {
			metadata[name] = doc.Metadata
		}
	}
	for _, app := range apps {
		if !app.resolved.Binding {
			continue
		}
		if meta := metadata[app.Name]; meta != nil && meta.Schema != nil {
			if err := typegen.ValidateBinding(meta.Schema); err != nil {
				return nil, fmt.Errorf("%s: %w", app.Name, err)
			}
		} else if bs != nil && app.Path != "" {
			return nil, fmt.Errorf("%s: %w", app.Name, typegen.ValidateBinding(nil))
		}
	}
	if bs == nil {
		if err := prepared.Write(io.Discard); err != nil {
			return nil, err
		}
	}
	for _, app := range apps {
		for _, name := range slices.Sorted(maps.Keys(app.resolved.expects)) {
			idx := slices.IndexFunc(apps, func(a manifestApp) bool { return a.Name == name })
			if unread[name] == nil && (idx < 0 || apps[idx].Path != "") {
				if changes := typegen.Changes(app.resolved.expects[name], metadata[name]); len(changes) != 0 {
					return nil, fmt.Errorf("%s has changed the typed contract expected by %s (%s); rebuild and publish the caller", name, app.Name, strings.Join(changes, ", "))
				}
			}
		}
	}
	return prepared, nil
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
				build, err := importRegistryBuild(ctx, upload.manager, upload.host, *app)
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
					opts := ociimage.AdaptOptions{
						Origin: upload.manager.baseURL, Source: repository.Reference.String() + "@" + image.Digest.String(),
						CheckedLayers: &checkedLayers, Bridges: bridges,
					}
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

type buildSession struct {
	upload  *imageUpload
	snapDir string
	session protocol.SessionResponse
	sources map[string]*sourceBuild
}

func (b *buildSession) start(ctx context.Context, apps []*manifestApp, dependencies []protocol.App) error {
	if len(apps)+len(dependencies) == 0 {
		return nil
	}
	request := protocol.AppsRequest{TTLSeconds: new(int64(buildSessionSeconds))}
	for _, app := range apps {
		if _, err := recipe.Read(os.DirFS(b.sources[app.Name].root), recipe.Deployment); err != nil {
			return fmt.Errorf("%s: %w; ship it as an image: app", app.Name, err)
		}
		request.Apps = append(request.Apps, protocol.App{
			Name: app.Name, Source: true, Access: &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{}}},
		})
	}
	for _, app := range dependencies {
		app.Requires, app.MayAct, app.Bindings = nil, nil, nil
		request.Apps = append(request.Apps, app)
	}
	created := b.upload.output.measure("build session", "create")
	err := b.upload.manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, request, &b.session)
	created()
	if err != nil {
		return err
	}
	b.session, err = waitSessionReady(ctx, b.upload.manager, b.session, b.upload.output)
	return err
}

func (b *buildSession) close(ctx context.Context) error {
	if b.session.Name == "" {
		return nil
	}
	return deleteSessionWithTimeout(ctx, b.upload.manager, b.session.Name, b.session.UID, time.Minute)
}

func (b *buildSession) extract(ctx context.Context, language, toolingDir, clientsDir string, args []string, stdout io.Writer) error {
	var src *sourceBuild
	for _, name := range slices.Sorted(maps.Keys(b.sources)) {
		if s := b.sources[name]; s.app.Path == args[0] {
			src = s
			break
		}
	}
	defer b.upload.output.measure(src.app.Name, "contract")()
	if language == "go" {
		served, err := b.serve(ctx, src, clientsDir)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(served)
	}
	holon, err := os.MkdirTemp("", "holon-contract-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(holon) }()
	if err := os.CopyFS(filepath.Join(holon, ".holon", "tooling"), os.DirFS(filepath.Join(toolingDir, language))); err != nil {
		return err
	}
	command := slices.Concat([]string{contractRunners[language].program}, typegen.RunnerCommand(language, path.Join(".holon", "tooling"), "."), []string{"."}, args[1:])
	reply, err := b.build(ctx, src.app.Name, runtimecontract.Build{Run: command}, holon, clientsDir, src.root)
	if err != nil {
		return err
	}
	if reply.Ran.ExitCode != 0 {
		return &typegen.RunnerError{Status: reply.Ran.ExitCode, Stderr: reply.Ran.Stderr}
	}
	if language == "typescript" {
		var served typegen.Served
		if json.Unmarshal([]byte(reply.Ran.Stdout), &served) == nil {
			if err := served.CheckNodePackages(src.app.Name); err != nil {
				return err
			}
			for _, s := range b.sources {
				if s.app.Path == args[0] && served.Signatures != nil {
					holon := filepath.Join(s.root, ".holon")
					if err := errors.Join(os.MkdirAll(holon, 0o755), os.WriteFile(filepath.Join(holon, "signatures.json"), served.Signatures, 0o644)); err != nil {
						return err
					}
				}
			}
		}
	}
	_, err = io.WriteString(stdout, reply.Ran.Stdout)
	return err
}

// serve reads the contract that a compiled app answers when it runs in the build session, before its page is built.
func (b *buildSession) serve(ctx context.Context, src *sourceBuild, clientsDir string) (*typegen.Served, error) {
	source, err := b.upload.overlay(ctx, src.app.Name, clientsDir, src.root)
	if err == nil {
		err = b.post(ctx, src.app.Name, "source", runtimecontract.Reload{Source: source}, new(protocol.ReloadAppResult))
	}
	if err != nil {
		return nil, err
	}
	return b.upload.manager.appContract(ctx, b.session.Name, src.app.Name)
}

func (b *buildSession) build(ctx context.Context, app string, build runtimecontract.Build, roots ...string) (reply runtimecontract.BuildReply, err error) {
	if build.Source, err = b.upload.overlay(ctx, app, roots...); err == nil {
		err = b.post(ctx, app, "build", build, &reply)
	}
	return reply, err
}

func (b *buildSession) post(ctx context.Context, app, route string, body, reply any) error {
	err := b.upload.manager.postSource(ctx, b.session.Name, app, route, body, reply)
	if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
		return fmt.Errorf("build %s: %s\n%s", app, failure.Message, strings.TrimSpace(failure.Output))
	} else if err != nil {
		return fmt.Errorf("build %s: %w", app, err)
	}
	return nil
}

func (b *buildSession) buildSource(ctx context.Context, src *sourceBuild, prepared *typegen.Prepared, meta *typegen.Metadata) (string, error) {
	app := *src.app
	if err := prepared.WriteClients(app.Name, src.root); err != nil {
		return "", err
	}
	build := runtimecontract.Build{Page: true, Freeze: &runtimecontract.Freeze{}}
	if d := app.resolved.descriptor; d != nil {
		build.Freeze.Labels = map[string]string{
			"io.modelcontextprotocol.server.name": d.Name, ocispec.AnnotationTitle: cmp.Or(d.Title, d.Name),
			ocispec.AnnotationVersion: d.Version, ocispec.AnnotationDescription: d.Description,
			ocispec.AnnotationURL: d.WebsiteURL, ocispec.AnnotationSource: d.Repository.URL,
		}
	}
	if checked, language, ok := prepared.CheckEntry(app.Name); ok {
		build.Run = slices.Concat(contractRunners[language].check, typegen.CheckArgs(typegen.CheckSpec{
			Language: language, Entry: checked, Extra: typegen.HookFiles(src.root, language),
			HasConfig: typegen.IsFile(filepath.Join(src.root, "tsconfig.json")), DevNull: "/dev/null",
		}))
	}
	built := b.upload.output.measure(app.Name, "build")
	reply, err := b.build(ctx, app.Name, build, src.root)
	built()
	if err != nil {
		return "", err
	}
	if reply.Ran != nil && reply.Ran.ExitCode != 0 {
		return "", fmt.Errorf("%s does not type-check against its typed contracts:\n%s", app.Name, strings.TrimSpace(reply.Ran.Stdout+reply.Ran.Stderr))
	}
	return b.upload.push(ctx, app, func(repository *remote.Repository) (ocispec.Descriptor, error) {
		manifest, err := repository.Resolve(ctx, reply.Image)
		if err == nil {
			manifest, err = ociimage.WithPlatform(ctx, repository, manifest)
		}
		if err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("read the image the build made: %w", err)
		}
		entries, annotations := []ocispec.Descriptor{manifest}, map[string]string{}
		if meta != nil {
			metadata, ownDigest, err := pushTypeMetadata(ctx, repository, meta, prepared.Documents())
			if err != nil {
				return ocispec.Descriptor{}, err
			}
			entries, annotations[ociimage.DigestAnnotation] = append(entries, metadata), ownDigest
		}
		return oras.PushBytes(ctx, repository, ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", entries, annotations))
	})
}

type imageUpload struct {
	buildOptions
	apps    []string
	mu      sync.Mutex
	grant   protocol.UploadGrant
	renewed bool
	// signedIn keeps each app's repository, whose client remembers how it signed in, for later uploads. A nil map keeps
	// none.
	signedIn map[string]*remote.Repository
	opened   chan *url.URL // receives where to put the next overlay, once openNext has opened an upload for it
}

// overlay packs what roots hold, pushes it to the app's repository, and returns the digest that names it there.
func (u *imageUpload) overlay(ctx context.Context, app string, roots ...string) (string, error) {
	defer u.output.measure(app, "source upload")()
	files, err := listSource(roots...)
	if err != nil {
		return "", err
	}
	overlay, err := packOverlay(ctx, files)
	if err != nil {
		return "", err
	}
	defer overlay.remove()
	return overlay.Digest.String(), u.pushOverlay(ctx, app, overlay)
}

func (u *imageUpload) pushOverlay(ctx context.Context, app string, overlay packedOverlay) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	err := u.repository(ctx, app, func(repository *remote.Repository, _ protocol.UploadGrant) error {
		select {
		case location := <-u.opened:
			// The registry may no longer know the upload, or take the grant. The push below finds out which.
			if putOverlay(ctx, repository, location, overlay) {
				return nil
			}
		default:
		}
		// Each attempt opens the file, because a push closes what it sends.
		file, err := os.Open(overlay.file)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		return repository.Blobs().Push(ctx, overlay.Descriptor, file)
	})
	if err != nil {
		return fmt.Errorf("upload the source of %s: %w", app, err)
	}
	return nil
}

// openNext opens an upload in the app's repository for u's next overlay, which then waits for one request less. It returns
// at once: an overlay that comes before the registry has answered opens an upload of its own, as one does for which the
// registry opened none. The registry drops an upload that nothing was put to, the platform's after a week.
func (u *imageUpload) openNext(ctx context.Context, group *sync.WaitGroup, app string) {
	repository, opened := u.signedIn[app], make(chan *url.URL, 1)
	u.opened = opened
	group.Go(func() {
		if location := openUpload(ctx, repository); location != nil {
			opened <- location
		}
	})
}

// openUpload opens an upload in repository and returns where to put what it is for, or nil if it opened none.
func openUpload(ctx context.Context, repository *remote.Repository) *url.URL {
	ctx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()
	scheme := "https"
	if repository.PlainHTTP {
		scheme = "http"
	}
	at := url.URL{Scheme: scheme, Host: repository.Reference.Host(), Path: "/v2/" + repository.Reference.Repository + "/blobs/uploads/"}
	request, err := http.NewRequestWithContext(pushScope(ctx, repository), http.MethodPost, at.String(), nil)
	if err != nil {
		return nil
	}
	response, err := repository.Client.Do(request)
	if err != nil {
		return nil
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		return nil
	}
	location, err := response.Location()
	// The source of an app goes to no other host than its registry.
	if err != nil || location.Scheme != at.Scheme || location.Host != at.Host {
		return nil
	}
	return location
}

// putOverlay puts overlay at location, which openUpload returned, and reports whether the registry took it. Since then
// the sign-in may have expired, which the platform's does after five minutes. A push with oras would send the expired one
// and fail. This request has its client sign in again, for which it has to be able to send the file twice.
func putOverlay(ctx context.Context, repository *remote.Repository, location *url.URL, overlay packedOverlay) bool {
	open := func() (io.ReadCloser, error) { return os.Open(overlay.file) }
	file, err := open()
	if err != nil {
		return false
	}
	query := location.Query()
	query.Set("digest", overlay.Digest.String())
	location.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(pushScope(ctx, repository), http.MethodPut, location.String(), file)
	if err != nil {
		_ = file.Close()
		return false
	}
	request.ContentLength, request.GetBody = overlay.Size, open
	request.Header.Set(protocol.HeaderContentType, "application/octet-stream")
	response, err := repository.Client.Do(request)
	if err != nil {
		return false
	}
	_ = response.Body.Close()
	return response.StatusCode == http.StatusCreated
}

// pushScope has a request to repository use the sign-in that a push to it uses.
func pushScope(ctx context.Context, repository *remote.Repository) context.Context {
	return auth.AppendRepositoryScope(ctx, repository.Reference, auth.ActionPull, auth.ActionPush)
}

func (u *imageUpload) push(ctx context.Context, app manifestApp, image func(*remote.Repository) (ocispec.Descriptor, error)) (string, error) {
	var reference string
	err := u.repository(ctx, app.Name, func(repository *remote.Repository, grant protocol.UploadGrant) error {
		pushed, err := image(repository)
		if err != nil {
			return err
		}
		if u.host == protocol.AdminHost && grant.Grant != "" {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			if _, err = appartifact.Publish(ctx, repository, pushed, mcpregistry.BuildRecord(app.resolved.App, app.resolved.descriptor), u.host); err != nil {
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
		if prefix := u.manager.info.ImageRepositoryPrefix; prefix != "" {
			registry, repository, _ := strings.Cut(prefix, "/")
			repositories := make(map[string]string, len(u.apps))
			for _, name := range u.apps {
				repositories[name] = repository + "/" + name
			}
			grant = protocol.UploadGrant{Registry: registry, Repositories: repositories}
		} else {
			err = u.manager.Call(ctx, u.host, protocol.ToolUploadGrant, protocol.UploadRequest{Apps: u.apps}, &grant)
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
		clear(u.signedIn)
	}
	if repo := u.signedIn[app]; repo != nil {
		return repo, u.grant, nil
	}
	var credential auth.CredentialFunc
	if u.grant.Grant != "" {
		credential = auth.StaticCredential(u.grant.Registry, auth.Credential{Username: protocol.UploadUsername, Password: u.grant.Grant})
	}
	repo, err := typegen.Repository(u.grant.Registry+"/"+u.grant.Repositories[app], u.HTTPClient, credential)
	if err == nil && u.signedIn != nil {
		u.signedIn[app] = repo
	}
	return repo, u.grant, err
}

// lasts reports whether u can still upload: with a grant that is not about to expire, or without a need for one.
func (u *imageUpload) lasts() bool {
	expiry, err := time.Parse(time.RFC3339, u.grant.ExpiresAt)
	return u.grant.Grant == "" || err == nil && time.Until(expiry) > accessSafety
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

func importRegistryBuild(ctx context.Context, manager *Client, host protocol.Host, app manifestApp) (protocol.ResolvedAppBuild, error) {
	var build protocol.ResolvedAppBuild
	var imported protocol.Import
	err := manager.Call(ctx, host, protocol.ToolImportRegistryPackage, protocol.ImportRegistryPackageRequest{App: app.Name, Registry: *app.resolved.pkg}, &imported)
	if err == nil {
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
	if err := manager.Call(ctx, host, protocol.ToolResolveAppBuild, *imported.Build, &build); err != nil {
		return build, err
	}
	if len(build.UnsupportedReasons) != 0 {
		return build, errors.New(strings.Join(build.UnsupportedReasons, "; "))
	}
	return build, nil
}

func pushTypeMetadata(ctx context.Context, repository *remote.Repository, metadata *typegen.Metadata, documents map[string]*typegen.Document) (ocispec.Descriptor, string, error) {
	own, err := typegen.NewDocument(metadata)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	var layers []ocispec.Descriptor
	push := func(doc *typegen.Document) error {
		layer, err := oras.PushBytes(ctx, repository, ociimage.ContractMediaType, doc.Data)
		layers = append(layers, layer)
		return err
	}
	if err := push(own); err != nil {
		return ocispec.Descriptor{}, "", err
	}
	for _, alias := range slices.Sorted(maps.Keys(metadata.Requires)) {
		if err := push(documents[metadata.Requires[alias]]); err != nil {
			return ocispec.Descriptor{}, "", err
		}
	}
	descriptor, err := oras.PackManifest(ctx, repository, oras.PackManifestVersion1_1, ociimage.ContractMediaType, oras.PackManifestOptions{
		Layers: layers, ManifestAnnotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"},
	})
	descriptor.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	return descriptor, own.Digest, err
}

func imageExpectations(ctx context.Context, image string, binding bool, options buildOptions) (string, map[string]*typegen.Metadata, error) {
	repository, err := typegen.ImageRepository(image, options.HTTPClient)
	var descriptor ocispec.Descriptor
	if err == nil {
		if descriptor, err = repository.Resolve(ctx, image); err != nil {
			err = fmt.Errorf("resolve %s: %w", image, err)
		}
	}
	if err != nil {
		return "", nil, err
	}
	pinned := repository.Reference.String() + "@" + descriptor.Digest.String()
	own, err := typegen.ReadDocument(ctx, repository, descriptor)
	if own == nil || err != nil {
		return pinned, nil, err
	}
	if binding && own.Schema != nil {
		if err := typegen.ValidateBinding(own.Schema); err != nil {
			return "", nil, fmt.Errorf("%s: %w", image, err)
		}
	}
	expects := map[string]*typegen.Metadata{}
	for alias, reference := range own.Requires {
		expected, err := typegen.FetchDocument(ctx, repository.Blobs(), reference)
		if err != nil {
			return "", nil, fmt.Errorf("%s: fetch expected %s contract %s: %w", image, alias, reference, err)
		}
		expects[alias] = expected.Metadata
	}
	return pinned, expects, nil
}

func snapshotSource(app manifestApp, destination string) (string, error) {
	dir, err := clientConfigDir("")
	if err != nil {
		return "", err
	}
	if clientutil.PathInside(filepath.Join(dir, "tls"), app.Path) {
		return "", fmt.Errorf("build context for %s must not contain Holon's certificate authority directory", app.Name)
	}
	return typegen.SnapshotSource(app.Name, app.Path, destination)
}

func checkSourceEntry(app manifestApp, root string) error {
	entry, err := typegen.SourceEntry(root)
	if err != nil {
		return err
	}
	refused := entry == "" || app.resolved.stdio
	if ext := filepath.Ext(entry); !refused && (ext == ".ts" || ext == ".js") {
		pkg, err := typegen.ReadPackageJSON(root)
		if err != nil {
			return err
		}
		refused = pkg.Launches()
	}
	if refused {
		return fmt.Errorf("%s: holon dev and holon deploy run an app from a server.go, server.py, server.ts or server.js entry; ship it as an image: app", app.Name)
	}
	return nil
}
