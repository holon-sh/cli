package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	validator "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"github.com/swaggest/jsonschema-go"
	"github.com/swaggest/refl"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/yaml"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
)

const (
	manifestFileName = "holon.yaml"
	dockerignoreFile = ".dockerignore"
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

	pkg        mcpregistry.Package
	types      *preparedTypes
	descriptor *mcpregistry.Descriptor
	expects    map[string]*typegen.Metadata
}

func (r resolvedApp) isStdio() bool { return r.pkg.Transport.Type == "stdio" }

type manifestApp struct {
	Mount string `description:"Browser path; defaults to /APP. Use / for the origin root." json:"mount,omitempty"`

	Name string `description:"Unique app DNS label." json:"name,omitempty" required:"true"`

	Image string `description:"SHA-256-pinned OCI image." json:"image,omitempty"`

	Descriptor string `description:"Image apps only: relative path of the image's server.json, which declares its inputs, egress and the apps it requires." json:"descriptor,omitempty"`

	Path     string `description:"Relative source directory." json:"path,omitempty"`
	source   typegen.Server
	resolved resolvedApp
}

func parseManifest(data []byte, file string) (manifestSpec, error) {
	sourceName := clientutil.Relative(file)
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
		label := fmt.Sprintf("%s: apps.%d", sourceName, i)
		a := &p.Apps[i]
		if a.Descriptor != "" && a.Image == "" {
			errs = append(errs, label+".descriptor requires image")
		}
		if (a.Path == "") == (a.Image == "") {
			errs = append(errs, label+": declare exactly one of path or image")
		}
		if a.Image != "" && !protocol.IsValidDigestImage(a.Image) {
			errs = append(errs, label+".image must use an explicit registry and sha256 digest")
		}
		if !protocol.ValidAppName(a.Name) {
			errs = append(errs, label+".name must be a non-reserved DNS label of at most 49 characters")
		}
		if a.Name != "" && names.Has(a.Name) {
			errs = append(errs, fmt.Sprintf("%s.name duplicates '%s'", label, a.Name))
		}
		names.Insert(a.Name)
		for _, field := range []struct {
			name, noun string
			value      *string
		}{{"path", "directory", &a.Path}, {"descriptor", "path", &a.Descriptor}} {
			if filepath.IsAbs(*field.value) {
				errs = append(errs, fmt.Sprintf("%s.%s must be a relative %s", label, field.name, field.noun))
			} else if *field.value != "" {
				*field.value = filepath.Join(filepath.Dir(file), *field.value)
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
		case typegen.Registry, typegen.Endpoint:
			app.source = server
		case typegen.OpenAPI:
			return nil, fmt.Errorf("%s: an OpenAPI document is a source of types only (holon types generate -s)", arg)
		}
		p.sources = append(p.sources, app)
		lookup[app.Name] = app
		names = append(names, app.Name)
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
	for _, apps := range [][]manifestApp{p.Apps, p.sources} {
		for _, app := range apps {
			if _, exists := lookup[app.Name]; !exists {
				lookup[app.Name] = app
			}
		}
	}
	return lookup
}

func (lookup manifestAppLookup) app(name string) (manifestApp, error) {
	if !protocol.ValidAppName(name) {
		return manifestApp{}, fmt.Errorf("invalid app name %q", name)
	}
	if app, exists := lookup[name]; exists {
		return app, nil
	}
	path, err := filepath.Abs(name)
	if _, statErr := os.Stat(filepath.Join(path, "server.json")); err != nil || statErr != nil {
		return manifestApp{}, fmt.Errorf("unknown app %q", name)
	}
	return manifestApp{Name: name, Path: path}, nil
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
	done, roots := make(map[string]bool, len(apps)), len(apps)
	for i := 0; i < len(apps); i++ {
		name := apps[i]
		if done[name] {
			continue
		}
		app, err := lookup.app(name)
		if err != nil {
			if i >= roots || slices.Contains(apps[roots:], name) {
				done[name] = true
				continue
			}
			return manifestSpec{}, err
		}
		stored := manifest.deployed[name]
		app.resolved = resolvedApp{App: protocol.App{
			Name: app.Name, Mount: app.Mount, Image: app.Image, Access: stored.Access, Registries: stored.Registries,
		}}
		if app.Path != "" {
			if info, statErr := os.Stat(app.Path); statErr != nil {
				return manifestSpec{}, fmt.Errorf("%s path: %w", app.Name, statErr)
			} else if !info.IsDir() {
				return manifestSpec{}, fmt.Errorf("%s path must be a directory", app.Name)
			}
			if app.resolved.descriptor, err = mcpregistry.ReadLocalDescriptor(filepath.Join(app.Path, "server.json")); errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		} else if app.Descriptor != "" {
			app.resolved.descriptor, err = mcpregistry.ReadLocalDescriptor(app.Descriptor)
		} else if reg, ok := app.source.(typegen.Registry); ok {
			app.resolved.descriptor, err = mcpregistry.Fetch(ctx, nil, protocol.RegistryRef(reg))
		}
		if err != nil {
			return manifestSpec{}, fmt.Errorf("%s descriptor: %w", app.Name, err)
		}
		if descriptor := app.resolved.descriptor; descriptor != nil {
			descriptor.Declare(&app.resolved.BuildRuntime)
			app.resolved.WellKnown = descriptor.WellKnown
		}
		if err := cmp.Or(resolveApp(&app), app.resolved.Egress.Validate(app.resolved.Env)); err != nil {
			return manifestSpec{}, fmt.Errorf("%s: %w", name, err)
		}
		resolved.Apps, done[name], apps = append(resolved.Apps, app), true, append(apps, app.resolved.Requires...)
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

func (p manifestSpec) installed() (names []string) {
	seen := make(map[string]bool, len(p.Apps))
	for _, app := range p.Apps {
		seen[app.Name] = true
	}
	for _, app := range p.Apps {
		for _, name := range app.resolved.Requires {
			if !seen[name] {
				names, seen[name] = append(names, name), true
			}
		}
	}
	return names
}

func resolveApp(app *manifestApp) error {
	if remote, ok := app.source.(typegen.Endpoint); ok {
		app.resolved.Remote = &protocol.Remote{URL: string(remote)}
		return app.resolved.Remote.Validate(nil)
	}
	d, pkg, port := app.resolved.descriptor, mcpregistry.Package{}, 0
	_, fromRegistry := app.source.(typegen.Registry)
	if d != nil && (len(d.Packages) != 0 || fromRegistry) {
		registryType := "oci"
		if fromRegistry {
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
	if fromRegistry && pkg.RegistryType == "oci" {
		app.resolved.Image = pkg.Identifier
	}
	app.resolved.pkg = pkg
	catalog, err := pkg.App()
	if err != nil {
		return err
	}
	app.resolved.Env, app.resolved.EnvTemplates, app.resolved.Args, app.resolved.Port = catalog.Env, catalog.EnvTemplates, catalog.Args, int32(cmp.Or(port, 3000))
	return nil
}

func (p manifestSpec) declarations() []protocol.App {
	apps := make([]protocol.App, len(p.Apps))
	for i, app := range p.Apps {
		apps[i] = app.resolved.App
	}
	return apps
}

func ProjectJSONSchema() ([]byte, error) {
	reflector := configurationReflector()
	reflected, err := reflector.Reflect(manifestSpec{}, jsonschema.InterceptNullability(func(p jsonschema.InterceptNullabilityParams) {
		p.Schema.RemoveType(jsonschema.Null)
	}))
	if err != nil {
		return nil, err
	}
	reflected.WithID(projectSchemaID).WithSchema("https://json-schema.org/draft/2020-12/schema").WithTitle("Holon project manifest")
	reflected.WithDescription("Field reference for holon.yaml. Declare at least one app. The CLI validates source choices, app names, paths, and references.")
	return json.MarshalIndent(reflected, "", "  ")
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
	reflected, err := reflector.Reflect(struct {
		Meta struct {
			Publisher struct {
				Holon mcpregistry.HolonMetadata `json:"sh.holon,omitempty"`
			} `json:"io.modelcontextprotocol.registry/publisher-provided,omitempty"`
		} `json:"_meta,omitempty"`
	}{})
	if err != nil {
		return nil, err
	}
	reflected.WithID("https://holon.sh/schema/v1/server.schema.json").WithSchema("https://json-schema.org/draft/2020-12/schema").WithTitle("Holon server metadata")
	reflected.WithDescription("Holon publisher metadata in server.json. Standard descriptor fields are defined by the MCP Registry specification.")
	return json.MarshalIndent(reflected, "", "  ")
}

func (manifestApp) Description() string { return "Declare exactly one source: path or image." }

const projectSchemaID = "https://holon.sh/schema/v1/project.schema.json"

var projectSchema = sync.OnceValues(func() (*validator.Compiler, *validator.Schema) {
	generated, err := ProjectJSONSchema()
	if err != nil {
		panic(err)
	}
	document, err := validator.UnmarshalJSON(bytes.NewReader(generated))
	if err != nil {
		panic(err)
	}
	compiler := validator.NewCompiler()
	if err := compiler.AddResource(projectSchemaID, document); err != nil {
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
	var problems []string
	var describe func(*validator.ValidationError)
	describe = func(e *validator.ValidationError) {
		for _, cause := range e.Causes {
			describe(cause)
		}
		if len(e.Causes) != 0 {
			return
		}
		problem := e.BasicOutput().Error.String()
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
				return refl.PopulateFieldsFromTags(p.PropertySchema.Items.SchemaOrBool.TypeObject, p.Field.Tag, func(o *refl.FieldsFromTagsOptions) {
					o.TagPrefix = "items."
				})
			}
			return nil
		}),
		jsonschema.InterceptSchema(func(p jsonschema.InterceptSchemaParams) (bool, error) {
			if t := refl.DeepIndirect(p.Value.Type()); p.Processed && t.Kind() == reflect.Struct && (t.Name() != "" || len(p.Schema.Properties) == 0) {
				p.Schema.AdditionalProperties = &jsonschema.SchemaOrBool{TypeBoolean: new(false)}
			}
			return false, nil
		}),
	}}
}
