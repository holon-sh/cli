package installation

import (
	"bytes"
	"cmp"
	"context"
	"embed"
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

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	validator "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"github.com/swaggest/jsonschema-go"
	"github.com/swaggest/refl"
	"golang.org/x/sync/errgroup"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"
	"sigs.k8s.io/yaml"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/scaffold"
	"github.com/holon-sh/cli/pkg/tooling"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	dockerignoreFile    = ".dockerignore"
	projectSchemaID     = "https://holon.sh/schema/v1/project.schema.json"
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
		"python":     {".venv/bin/python", []string{"uv", "run", "--no-sync", "--with", "mypy==2.4.0", "python"}},
	}
)

type manifestSpec struct {
	Origin   string        `description:"Installation this project runs on, such as acme.holon.tools. --origin and HOLON_ORIGIN override it." json:"origin,omitempty"`
	Apps     []manifestApp `description:"Applications in this project." json:"apps,omitempty"`
	file     string
	sources  []manifestApp
	deployed map[string]protocol.App
}

type resolvedApp struct {
	protocol.App
	pkg        *protocol.RegistrySource
	types      *preparedTypes
	descriptor *mcpregistry.Descriptor
	stdio      bool
	expects    map[string]*typegen.Metadata
}

type manifestApp struct {
	Mount      string `description:"Browser path; defaults to /APP. Use / for the origin root." json:"mount,omitempty"`
	Name       string `description:"Unique app DNS label." json:"name,omitempty" required:"true"`
	Image      string `description:"SHA-256-pinned OCI image." json:"image,omitempty"`
	Descriptor string `description:"Image apps only: relative path of the image's server.json, which declares its inputs, egress and the apps it requires." json:"descriptor,omitempty"`
	Path       string `description:"Relative source directory." json:"path,omitempty"`
	registry   *protocol.RegistryRef
	remote     string
	resolved   resolvedApp
}

func (manifestApp) Description() string { return "Declare exactly one source: path or image." }

func parseManifest(data []byte, file string) (manifestSpec, error) {
	sourceName := scaffold.Relative(file)
	document, err := yaml.YAMLToJSONStrict(data)
	if err != nil {
		return manifestSpec{}, fmt.Errorf("%s: %w", sourceName, err)
	}
	if problems := validateProject(document); len(problems) != 0 {
		return manifestSpec{}, fmt.Errorf("%s: %s", sourceName, strings.Join(problems, "\n"+sourceName+": "))
	}
	p := manifestSpec{file: file}
	if err := json.Unmarshal(document, &p); err != nil {
		return manifestSpec{}, fmt.Errorf("%s: %w", sourceName, err)
	}
	var errs []string
	if _, err := canonicalOrigin(p.Origin); p.Origin != "" && err != nil {
		errs = append(errs, sourceName+": "+err.Error())
	}
	if len(p.Apps) == 0 {
		errs = append(errs, sourceName+": apps must contain at least one entry")
	}
	names := sets.New[string]()
	for i := range p.Apps {
		label, a := fmt.Sprintf("%s: apps.%d", sourceName, i), &p.Apps[i]
		for _, check := range []struct {
			bad bool
			msg string
		}{
			{a.Descriptor != "" && a.Image == "", ".descriptor requires image"},
			{(a.Path == "") == (a.Image == ""), ": declare exactly one of path or image"},
			{a.Image != "" && !protocol.IsValidDigestImage(a.Image), ".image must use an explicit registry and sha256 digest"},
			{!protocol.ValidAppName(a.Name), ".name must be a non-reserved DNS label of at most 49 characters"},
			{a.Name != "" && names.Has(a.Name), fmt.Sprintf(".name duplicates '%s'", a.Name)},
		} {
			if check.bad {
				errs = append(errs, label+check.msg)
			}
		}
		names.Insert(a.Name)
		for _, f := range []struct {
			v   *string
			msg string
		}{{&a.Path, "path must be a relative directory"}, {&a.Descriptor, "descriptor must be a relative path"}} {
			if filepath.IsAbs(*f.v) {
				errs = append(errs, label+"."+f.msg)
			} else if *f.v != "" {
				*f.v = filepath.Join(filepath.Dir(file), *f.v)
			}
		}
	}
	if len(errs) > 0 {
		slices.Sort(errs)
		return manifestSpec{}, errors.New(strings.Join(errs, "\n"))
	}
	return p, nil
}

func (p *manifestSpec) selectApps(args []string) ([]string, error) {
	if len(args) == 0 && p.file != "" {
		return nil, nil
	}
	lookup := p.appLookup()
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
		if _, exists := lookup[source.Alias]; exists {
			return nil, fmt.Errorf("app %s is declared twice", source.Alias)
		}
		app := manifestApp{Name: source.Alias}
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
		p.sources, lookup[app.Name], names = append(p.sources, app), app, append(names, app.Name)
	}
	if len(args) == 0 {
		matches, _ := filepath.Glob(filepath.Join("*", "server.json"))
		for _, match := range matches {
			app, err := lookup.app(filepath.Dir(match))
			if err != nil {
				return nil, err
			}
			p.sources = append(p.sources, app)
		}
		if len(p.sources) == 0 {
			return nil, errors.New("no holon.yaml and no ./*/server.json; name apps as APP=SOURCE")
		}
	}
	for _, name := range names {
		if _, err := lookup.app(name); err != nil {
			return nil, err
		}
	}
	return names, nil
}

type manifestAppLookup map[string]manifestApp

func (p manifestSpec) appLookup() manifestAppLookup {
	lookup := make(manifestAppLookup, len(p.Apps)+len(p.sources))
	for _, app := range slices.Concat(p.Apps, p.sources) {
		if _, exists := lookup[app.Name]; !exists {
			lookup[app.Name] = app
		}
	}
	return lookup
}

func (lookup manifestAppLookup) app(name string) (manifestApp, error) {
	if !protocol.ValidAppName(name) {
		return manifestApp{}, fmt.Errorf("invalid app name %q", name)
	}
	if app, ok := lookup[name]; ok {
		return app, nil
	}
	p, err := filepath.Abs(name)
	if _, statErr := os.Stat(filepath.Join(p, "server.json")); err != nil || statErr != nil {
		return manifestApp{}, fmt.Errorf("unknown app %q", name)
	}
	return manifestApp{Name: name, Path: p}, nil
}

func resolveManifestGraph(ctx context.Context, manifest manifestSpec, apps ...string) (manifestSpec, error) {
	lookup := manifest.appLookup()
	if len(apps) == 0 {
		for _, app := range slices.Concat(manifest.Apps, manifest.sources) {
			apps = append(apps, app.Name)
		}
	}
	resolved := manifest
	resolved.Apps = nil
	done, roots := sets.New[string](), len(apps)
	for i := 0; i < len(apps); i++ {
		name := apps[i]
		if done.Has(name) {
			continue
		}
		app, err := lookup.app(name)
		if err != nil {
			if i >= roots || slices.Contains(apps[roots:], name) {
				done.Insert(name)
				continue
			}
			return manifestSpec{}, err
		}
		stored := manifest.deployed[name]
		app.resolved = resolvedApp{App: protocol.App{
			Name: app.Name, Mount: app.Mount, Image: app.Image, Access: stored.Access, Registries: stored.Registries,
		}}
		switch {
		case app.Path != "":
			if info, statErr := os.Stat(app.Path); statErr != nil {
				return manifestSpec{}, fmt.Errorf("%s path: %w", app.Name, statErr)
			} else if !info.IsDir() {
				return manifestSpec{}, fmt.Errorf("%s path must be a directory", app.Name)
			}
			if app.resolved.descriptor, err = readServerDescriptor(filepath.Join(app.Path, "server.json")); errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		case app.Descriptor != "":
			app.resolved.descriptor, err = readServerDescriptor(app.Descriptor)
		case app.registry != nil:
			app.resolved.descriptor, err = mcpregistry.Fetch(ctx, nil, *app.registry)
		}
		if err != nil {
			return manifestSpec{}, fmt.Errorf("%s descriptor: %w", app.Name, err)
		}
		if d := app.resolved.descriptor; d != nil {
			d.Declare(&app.resolved.BuildRuntime)
			app.resolved.WellKnown = d.WellKnown
		}
		if err := resolveApp(&app); err != nil {
			return manifestSpec{}, fmt.Errorf("%s: %w", name, err)
		}
		if err := app.resolved.Egress.Validate(app.resolved.Env); err != nil {
			return manifestSpec{}, fmt.Errorf("%s: %w", name, err)
		}
		resolved.Apps = append(resolved.Apps, app)
		done.Insert(name)
		apps = append(apps, app.resolved.Requires...)
	}
	slices.SortFunc(resolved.Apps, func(a, b manifestApp) int { return strings.Compare(a.Name, b.Name) })
	declared := resolved.declarations()
	if err := protocol.ValidateAppMounts(declared); err != nil {
		return manifestSpec{}, err
	}
	for _, name := range resolved.installed() {
		declared = append(declared, protocol.App{Name: name})
	}
	if problems := protocol.Dependencies(declared); len(problems) != 0 {
		return manifestSpec{}, errors.New(strings.Join(problems, "; "))
	}
	return resolved, nil
}

func (p manifestSpec) installed() []string {
	seen := sets.New[string]()
	for _, app := range p.Apps {
		seen.Insert(app.Name)
	}
	var names []string
	for _, app := range p.Apps {
		for _, name := range app.resolved.Requires {
			if !seen.Has(name) {
				names = append(names, name)
				seen.Insert(name)
			}
		}
	}
	return names
}

func resolveApp(app *manifestApp) error {
	if app.remote != "" {
		app.resolved.Remote = &protocol.Remote{URL: app.remote}
		return app.resolved.Remote.Validate(nil)
	}
	d, pkg, port := app.resolved.descriptor, mcpregistry.Package{}, 0
	if d != nil && (len(d.Packages) != 0 || app.registry != nil) {
		registryType := "oci"
		if app.registry != nil {
			registryType = ""
		}
		var err error
		if pkg, err = mcpregistry.SelectPackage(d, protocol.PackageSelection{RegistryType: registryType}); err != nil {
			return err
		}
		if port, err = pkg.Port(); err != nil {
			return err
		}
	}
	if app.registry != nil {
		if pkg.RegistryType == "oci" {
			app.resolved.Image = pkg.Identifier
		} else {
			app.resolved.pkg = &protocol.RegistrySource{RegistryRef: *app.registry, Package: &protocol.PackageSelection{RegistryType: pkg.RegistryType, Identifier: pkg.Identifier}}
		}
	}
	app.resolved.stdio = pkg.Transport.Type == "stdio"
	catalog, err := pkg.App()
	if err != nil {
		return err
	}
	app.resolved.Env, app.resolved.EnvTemplates, app.resolved.Args, app.resolved.Port = catalog.Env, catalog.EnvTemplates, catalog.Args, int32(cmp.Or(port, 3000))
	return nil
}

func (p manifestSpec) declarations() []protocol.App {
	apps := make([]protocol.App, 0, len(p.Apps))
	for _, app := range p.Apps {
		apps = append(apps, app.resolved.App)
	}
	return apps
}

func regularNoSymlink(p, label string) error {
	info, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular file, not a symlink or directory: %s", label, p)
	}
	return nil
}

func readServerDescriptor(p string) (*mcpregistry.Descriptor, error) {
	if err := regularNoSymlink(p, "server descriptor"); err != nil {
		return nil, err
	}
	file, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := clientutil.ReadLimited(file, mcpregistry.MaxDescriptorBytes)
	if err != nil {
		return nil, err
	}
	return mcpregistry.ParseLocalDescriptor(data)
}

func marshalJSONSchema(reflector jsonschema.Reflector, v any, id, title, desc string, opts ...func(*jsonschema.ReflectContext)) ([]byte, error) {
	reflected, err := reflector.Reflect(v, opts...)
	if err != nil {
		return nil, err
	}
	reflected.WithID(id).WithSchema("https://json-schema.org/draft/2020-12/schema").WithTitle(title).WithDescription(desc)
	return json.MarshalIndent(reflected, "", "  ")
}

func ProjectJSONSchema() ([]byte, error) {
	return marshalJSONSchema(configurationReflector(), manifestSpec{}, projectSchemaID, "Holon project manifest",
		"Field reference for holon.yaml. Declare at least one app. The CLI validates source choices, app names, paths, and references.",
		jsonschema.InterceptNullability(func(p jsonschema.InterceptNullabilityParams) { p.Schema.RemoveType(jsonschema.Null) }))
}

func ServerJSONSchema() ([]byte, error) {
	type Delegation struct {
		MayAct bool `description:"Whether the required app may act for this server: a call it makes as this server counts as this server's own, for a person who lets this server act for them." json:"mayAct,omitempty"`
	}
	type registryRequirement struct {
		protocol.RegistryRef
		Delegation
	}
	type endpointRequirement struct {
		URL string `description:"URL of a running MCP server." format:"uri" json:"url" required:"true"`
		Delegation
	}
	reflector := configurationReflector()
	reflector.AddTypeMapping(mcpregistry.Requirement{}, jsonschema.OneOf(Delegation{}, registryRequirement{}, endpointRequirement{}))
	return marshalJSONSchema(reflector, struct {
		Meta struct {
			Publisher struct {
				Holon mcpregistry.HolonMetadata `json:"sh.holon,omitempty"`
			} `json:"io.modelcontextprotocol.registry/publisher-provided,omitempty"`
		} `json:"_meta,omitempty"`
	}{}, "https://holon.sh/schema/v1/server.schema.json", "Holon server metadata",
		"Holon publisher metadata in server.json. Standard descriptor fields are defined by the MCP Registry specification.")
}

var projectSchema = sync.OnceValues(func() (*validator.Compiler, *validator.Schema) {
	generated, err := ProjectJSONSchema()
	var document any
	if err == nil {
		document, err = validator.UnmarshalJSON(bytes.NewReader(generated))
	}
	compiler := validator.NewCompiler()
	if err == nil {
		err = compiler.AddResource(projectSchemaID, document)
	}
	if err != nil {
		panic(err)
	}
	return compiler, compiler.MustCompile(projectSchemaID)
})

func validateProject(data []byte) []string {
	compiler, schema := projectSchema()
	instance, err := validator.UnmarshalJSON(bytes.NewReader(data))
	if err == nil {
		err = schema.Validate(instance)
	}
	if err == nil {
		return nil
	}
	invalid, ok := errors.AsType[*validator.ValidationError](err)
	if !ok {
		return []string{err.Error()}
	}
	printer := message.NewPrinter(language.English)
	var problems []string
	var describe func(*validator.ValidationError)
	describe = func(e *validator.ValidationError) {
		for _, cause := range e.Causes {
			describe(cause)
		}
		if len(e.Causes) != 0 {
			return
		}
		problem := e.ErrorKind.LocalizedString(printer)
		if unknown, ok := e.ErrorKind.(*kind.AdditionalProperties); ok {
			var allowed []string
			if parent, err := compiler.Compile(e.SchemaURL); err == nil {
				allowed = slices.Sorted(maps.Keys(parent.Properties))
			}
			problem = fmt.Sprintf("unknown field %s; allowed: %s", strings.Join(unknown.Properties, ", "), strings.Join(allowed, ", "))
		}
		if len(e.InstanceLocation) != 0 {
			problem = strings.Join(e.InstanceLocation, ".") + ": " + problem
		}
		problems = append(problems, problem)
	}
	describe(invalid)
	return problems
}

func configurationReflector() jsonschema.Reflector {
	return jsonschema.Reflector{DefaultOptions: []func(*jsonschema.ReflectContext){
		jsonschema.InterceptProp(func(p jsonschema.InterceptPropParams) error {
			if p.Processed && p.PropertySchema.Items != nil {
				return refl.PopulateFieldsFromTags(p.PropertySchema.Items.SchemaOrBool.TypeObject, p.Field.Tag, func(o *refl.FieldsFromTagsOptions) { o.TagPrefix = "items." })
			}
			return nil
		}),
		jsonschema.InterceptSchema(func(p jsonschema.InterceptSchemaParams) (bool, error) {
			if p.Processed {
				if t := refl.DeepIndirect(p.Value.Type()); t.Kind() == reflect.Struct && (t.Name() != "" || len(p.Schema.Properties) == 0) {
					p.Schema.AdditionalProperties = &jsonschema.SchemaOrBool{TypeBoolean: new(false)}
				}
			}
			return false, nil
		}),
	}}
}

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
	prepared          *typegen.Prepared
	root, fingerprint string
	metadata          *typegen.Metadata
	unserved          bool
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

func prepareManifestTypes(ctx context.Context, manifest manifestSpec, options buildOptions, served map[string]*typegen.Served) (_ manifestSpec, _ func(), err error) {
	defer options.output.measure("apps", "prepare contracts")()
	manifest.Apps = slices.Clone(manifest.Apps)
	byApp, typed := map[string]typegen.Server{}, map[string]bool{}
	var consumers []typegen.Consumer
	typeOptions := typegen.Options{Env: options.Env, HTTPClient: options.HTTPClient, Stderr: options.output.logs()}
	prepareOptions := typeOptions
	if options.build != nil {
		prepareOptions.Run = options.build.extract
	}
	var pathApps []*manifestApp
	for i := range manifest.Apps {
		app := &manifest.Apps[i]
		if app.Path == "" {
			continue
		}
		answer, ok := served[app.Name]
		if ok {
			findings, err := answer.Check(app.resolved.Access.Tools)
			if err != nil {
				return manifestSpec{}, nil, fmt.Errorf("%s: %w", app.Name, err)
			}
			options.output.findings(app.Name, findings)
		}
		p := &preparedTypes{unserved: served != nil && !ok}
		app.resolved.types = p
		consumer, err := typegen.AppConsumer(app.Name, app.Path)
		if err == nil && consumer != nil && !slices.Contains([]string{"", app.Path}, consumer.Server.Dir) {
			err = fmt.Errorf("holon dev and holon deploy run the server entry at an app's root, and this app keeps its MCP server in %s; ship it as an image: app", consumer.Server.Dir)
		}
		if err != nil {
			return manifestSpec{}, nil, fmt.Errorf("%s: %w", app.Name, err)
		}
		pathApps, byApp[app.Name] = append(pathApps, app), typegen.Path{Dir: app.Path, Served: answer}
		if consumer != nil {
			if p.unserved {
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
	if options.host == protocol.DevHost {
		if err := typegen.MapClients(consumers, typeOptions); err != nil {
			return manifestSpec{}, nil, err
		}
	}
	remove := func() {}
	if served == nil {
		parent, err := os.MkdirTemp("", "holon-types-")
		if err != nil {
			return manifestSpec{}, nil, err
		}
		remove = func() { _ = os.RemoveAll(parent) }
		defer func() {
			if err != nil {
				remove()
			}
		}()
		for _, app := range pathApps {
			if clientutil.PathInside(parent, app.Path) {
				return manifestSpec{}, nil, fmt.Errorf("%s: build metadata must be outside application source", app.Name)
			}
			p := app.resolved.types
			p.root = filepath.Join(parent, "sources", app.Name)
			if p.fingerprint, err = snapshotSource(*app, p.root); err != nil {
				return manifestSpec{}, nil, err
			}
		}
		if options.host == protocol.DevHost {
			return manifest, remove, nil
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
			return manifestSpec{}, nil, err
		}
		running = options.build.session.Name
	}
	unread := map[string]error{}
	for _, app := range started {
		if doc, err := options.manager.appDocument(ctx, running, app.Name); err != nil {
			unread[app.Name] = err
		} else {
			byApp[app.Name] = doc
		}
	}
	for _, name := range manifest.installed() {
		if _, deployed := manifest.deployed[name]; !needed[name] && deployed {
			continue
		}
		doc, err := options.manager.appDocument(ctx, cmp.Or(options.session, protocol.ProductionName), name)
		if HTTPStatus(err) == http.StatusNotFound {
			return manifestSpec{}, nil, fmt.Errorf("%s is neither an app in this project nor on the installation; declare it in holon.yaml or add it to the installation", name)
		}
		if err != nil {
			unread[name] = err
			continue
		}
		byApp[name] = doc
	}
	var reported []error
	for _, name := range slices.Sorted(maps.Keys(unread)) {
		reported = append(reported, fmt.Errorf("%s: %w", name, unread[name]))
	}
	options.output.problem("MCP contracts", errors.Join(reported...))
	lookup := manifest.appLookup()
	for i := range consumers {
		for _, name := range lookup[consumers[i].Name].resolved.Requires {
			if server, ok := byApp[name]; ok {
				consumers[i].Sources = append(consumers[i].Sources, typegen.Source{Alias: name, Server: server})
			}
		}
	}
	prepared, err := typegen.Prepare(ctx, consumers, prepareOptions)
	if err != nil {
		return manifestSpec{}, nil, err
	}
	metadata, servers := prepared.Metadata(), prepared.Servers()
	for name, server := range byApp {
		if doc, ok := server.(*typegen.Document); ok {
			metadata[name] = doc.Metadata
		}
	}
	for _, app := range pathApps {
		p := app.resolved.types
		p.prepared, p.metadata = prepared, metadata[app.Name]
		app.resolved.descriptor = cmp.Or(app.resolved.descriptor, servers[app.Name])
		if d := app.resolved.descriptor; d != nil && p.metadata == nil {
			p.metadata = &typegen.Metadata{Identity: typegen.Identity{Name: d.Name, Version: d.Version}}
		}
		metadata[app.Name] = p.metadata
	}
	if options.host == protocol.DevHost {
		if err := prepared.Write(io.Discard); err != nil {
			return manifestSpec{}, nil, err
		}
	}
	for _, app := range manifest.Apps {
		for _, name := range slices.Sorted(maps.Keys(app.resolved.expects)) {
			if dep, ok := lookup[name]; unread[name] != nil || ok && dep.Path == "" {
				continue
			}
			if changes := typegen.Changes(app.resolved.expects[name], metadata[name]); len(changes) != 0 {
				return manifestSpec{}, nil, fmt.Errorf("%s has changed the typed contract expected by %s (%s); rebuild and publish the caller", name, app.Name, strings.Join(changes, ", "))
			}
		}
	}
	return manifest, remove, nil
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
			if app.resolved.pkg != nil {
				build, err := importRegistryBuild(ctx, options.manager, options.host, *app)
				app.resolved.Image, app.resolved.Port = build.Image, build.Runtime.Port
				return err
			}
			var err error
			app.resolved.Image, err = upload.push(ctx, *app, func(repository *remote.Repository, _ protocol.UploadGrant) (ocispec.Descriptor, error) {
				source, err := sourceRepository(app.resolved.Image, options.HTTPClient)
				var image ocispec.Descriptor
				if err == nil {
					image, err = ociimage.Copy(ctx, source, repository, app.resolved.Image)
				}
				if err != nil {
					return image, fmt.Errorf("import %s: %w", app.Name, err)
				}
				if app.resolved.stdio {
					opts := ociimage.AdaptOptions{
						Origin: options.manager.baseURL, Source: repository.Reference.String() + "@" + image.Digest.String(),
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
	err := group.Wait()
	return manifest, err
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
	err := group.Wait()
	return manifest, err
}

type sourceBuild struct {
	app    manifestApp
	entry  string
	recipe recipe.Recipe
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
		b.sources[app.Path] = sourceBuild{app: *app, entry: entry, recipe: steps}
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
	source := b.sources[args[1]]
	defer b.output.measure(source.app.Name, "contract")()
	directory, err := os.MkdirTemp("", "holon-contract-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	holon := filepath.Join(directory, "holon")
	if err := os.CopyFS(filepath.Join(holon, ".holon", "tooling"), os.DirFS(filepath.Join(toolingDir, language))); err != nil {
		return err
	}
	command := slices.Concat([]string{contractRunners[language].program}, typegen.RunnerCommand(language, path.Join(".holon", "tooling")), []string{args[0], "."}, args[2:])
	reply, err := b.build(ctx, source.app.Name, []string{holon, source.app.resolved.types.root}, runtimecontract.Plan{Install: runtimecontract.Install{Commands: source.recipe.Deploy.Install}}, runtimecontract.Build{Run: command})
	if err != nil {
		return err
	}
	if reply.Ran.ExitCode != 0 {
		return &typegen.RunnerError{Status: reply.Ran.ExitCode, Stderr: reply.Ran.Stderr}
	}
	_, err = io.WriteString(stdout, reply.Ran.Stdout)
	return err
}

func (b *buildSession) build(ctx context.Context, app string, roots []string, plan runtimecontract.Plan, build runtimecontract.Build) (runtimecontract.BuildReply, error) {
	if err := errors.Join(writeHolonFile(roots[0], runtimecontract.PlanFile, plan), writeHolonFile(roots[0], runtimecontract.BuildFile, build)); err != nil {
		return runtimecontract.BuildReply{}, err
	}
	_, file, err := packOverlay(ctx, roots...)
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
		checker := typegen.Checker(language)
		script, err := tooling.File(language, checker)
		if err == nil {
			err = writeSourceFile(p.root, path.Join(".holon", checker), script)
		}
		if err != nil {
			return "", err
		}
		build.Run = slices.Concat(contractRunners[language].check, []string{path.Join(".holon", checker), "check", checked})
	}
	built := options.output.measure(app.Name, "build")
	reply, err := options.build.build(ctx, app.Name, []string{p.root},
		runtimecontract.Plan{Install: runtimecontract.Install{Commands: source.recipe.Deploy.Install}, Prepare: source.recipe.Deploy.Build}, build)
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
	return upload.push(ctx, app, func(repository *remote.Repository, grant protocol.UploadGrant) (ocispec.Descriptor, error) {
		development, err := remote.NewRepository(grant.Registry + "/" + protocol.BaseRepository)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		development.Client = repository.Client
		ctx := auth.AppendRepositoryScope(ctx, repository.Reference, auth.ActionPull, auth.ActionPush)
		ctx = auth.AppendRepositoryScope(ctx, development.Reference, auth.ActionPull)
		var labels map[string]string
		if d := app.resolved.descriptor; d != nil {
			labels = map[string]string{
				"io.modelcontextprotocol.server.name": d.Name, ocispec.AnnotationTitle: cmp.Or(d.Title, d.Name),
				ocispec.AnnotationVersion: d.Version, ocispec.AnnotationDescription: d.Description,
				ocispec.AnnotationURL: d.WebsiteURL, ocispec.AnnotationSource: d.Repository.URL,
			}
		}
		manifest, err := assembleImage(ctx, repository, development, frozen, slices.Concat(source.recipe.Serve, []string{source.entry}), labels)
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
		data, _ := json.Marshal(ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex, Manifests: entries, Annotations: annotations})
		return oras.PushBytes(ctx, repository, ocispec.MediaTypeImageIndex, data)
	})
}

func assembleImage(ctx context.Context, repository, development *remote.Repository, frozen digest.Digest, start []string, labels map[string]string) (ocispec.Descriptor, error) {
	var frozenManifest ocispec.Manifest
	if err := fetchReference(ctx, repository, frozen.String(), &frozenManifest); err != nil {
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
	if err = fetchReference(ctx, development, named.Reference, &index); errors.Is(err, errdef.ErrNotFound) {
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
	data, err := content.FetchAll(ctx, development, child)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	assembled, err := ociimage.Edit(ctx, development, repository, child.MediaType, data, func(image *ociimage.Image) error {
		mounts, mountCtx := errgroup.WithContext(ctx)
		for _, layer := range image.Layers {
			mounts.Go(func() error {
				return repository.Mount(mountCtx, layer, development.Reference.Repository, func() (io.ReadCloser, error) { return nil, missing })
			})
		}
		production := []string{"HOME=/tmp", "NODE_ENV=production", "PYTHONUNBUFFERED=1"}
		env := slices.DeleteFunc(slices.Clone(image.Config.Env), func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			return slices.ContainsFunc(production, func(v string) bool { return strings.HasPrefix(v, name+"=") })
		})
		merged := map[string]string{}
		maps.Copy(merged, image.Config.Labels)
		maps.Copy(merged, labels)
		for key, value := range map[string]any{
			"Entrypoint": start, "Cmd": nil, "WorkingDir": frozenConfig.Config.WorkingDir,
			"Env": append(env, production...), "Labels": merged,
		} {
			image.Runtime[key], _ = json.Marshal(value)
		}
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

func fetchReference(ctx context.Context, target oras.ReadOnlyTarget, reference string, value any) error {
	_, data, err := oras.FetchBytes(ctx, target, reference, oras.FetchBytesOptions{MaxBytes: 4 << 20})
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

type imageUpload struct {
	buildOptions
	manifest     manifestSpec
	mu           sync.Mutex
	grant        protocol.UploadGrant
	renewed      bool
	repositories map[string]*remote.Repository
}

func (u *imageUpload) push(ctx context.Context, app manifestApp, image func(*remote.Repository, protocol.UploadGrant) (ocispec.Descriptor, error)) (string, error) {
	var reference string
	err := u.repository(ctx, app.Name, func(repository *remote.Repository, grant protocol.UploadGrant) error {
		pushed, err := image(repository, grant)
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
		grant, err := imageDestination(ctx, u.manager, u.host, u.manifest)
		if err == nil {
			switch {
			case !protocol.ValidRegistryHost(grant.Registry):
				err = errors.New("upload grant has an invalid registry")
			case grant.Grant != "" && !validToken(grant.Grant):
				err = errors.New("upload grant is invalid")
			default:
				if i := slices.IndexFunc(u.manifest.Apps, func(a manifestApp) bool { return !protocol.ValidRepository(grant.Repositories[a.Name]) }); i >= 0 {
					err = fmt.Errorf("upload grant has an invalid repository for %s", u.manifest.Apps[i].Name)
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

func imageRepository(name, grant string, client *http.Client) (*remote.Repository, error) {
	repository, err := remote.NewRepository(name)
	if err != nil {
		return nil, err
	}
	credential := auth.StaticCredential(repository.Reference.Registry, auth.Credential{Username: protocol.UploadUsername, Password: grant})
	if grant == "" {
		if credential, err = typegen.DockerCredential(nil); err != nil {
			return nil, err
		}
	}
	repository.Client = &auth.Client{Client: cmp.Or(client, retry.DefaultClient), Cache: auth.NewCache(), Credential: credential}
	return repository, nil
}

func sourceRepository(image string, client *http.Client) (*remote.Repository, error) {
	named, err := ociimage.Parse(image)
	if err != nil {
		return nil, err
	}
	return imageRepository(named.Name(), "", client)
}

func pushTypeMetadata(ctx context.Context, repository *remote.Repository, metadata *typegen.Metadata, documents map[string]*typegen.Document) (ocispec.Descriptor, string, error) {
	own, err := typegen.NewDocument(metadata)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	blobs := []*typegen.Document{own}
	for _, alias := range slices.Sorted(maps.Keys(metadata.Requires)) {
		blobs = append(blobs, documents[metadata.Requires[alias]])
	}
	layers := make([]ocispec.Descriptor, 0, len(blobs))
	for _, blob := range blobs {
		layer, err := oras.PushBytes(ctx, repository, ociimage.ContractMediaType, blob.Data)
		if err != nil {
			return ocispec.Descriptor{}, "", err
		}
		layers = append(layers, layer)
	}
	descriptor, err := oras.PackManifest(ctx, repository, oras.PackManifestVersion1_1, ociimage.ContractMediaType, oras.PackManifestOptions{
		Layers: layers, ManifestAnnotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"},
	})
	descriptor.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	return descriptor, own.Digest, err
}

func imageExpectations(ctx context.Context, image string, options buildOptions) (string, map[string]*typegen.Metadata, error) {
	repository, err := sourceRepository(image, options.HTTPClient)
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
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	if clientutil.PathInside(filepath.Join(dir, "holon", "tls"), app.Path) {
		return "", fmt.Errorf("build context for %s must not contain Holon's certificate authority directory", app.Name)
	}
	return typegen.SnapshotSource(app.Name, app.Path, destination)
}

func sourceAppEntry(app manifestApp, root string) (string, error) {
	if _, err := hookartifact.Discover(os.DirFS(root)); err != nil {
		return "", err
	}
	entry, err := typegen.SourceEntry(root)
	if err != nil {
		return "", err
	}
	ext := filepath.Ext(entry)
	var pkg typegen.PackageJSON
	if ext == ".ts" || ext == ".js" {
		data, err := os.ReadFile(filepath.Join(root, "package.json"))
		if err == nil {
			err = json.Unmarshal(data, &pkg)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	if app.resolved.stdio || pkg.Launches() || !slices.Contains([]string{".py", ".ts", ".js"}, ext) {
		return "", fmt.Errorf("%s: holon dev and holon deploy run an app from a server.py, server.ts or server.js entry; ship it as an image: app", app.Name)
	}
	return entry, nil
}
