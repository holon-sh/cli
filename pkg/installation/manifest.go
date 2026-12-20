package installation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/swaggest/jsonschema-go"
	"github.com/swaggest/refl"
	"go.yaml.in/yaml/v4"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/scaffold"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
)

const dockerignoreFile = ".dockerignore"

type manifestSpec struct {
	Origin  string        `description:"Installation this project runs on, such as acme.holon.tools. --origin and HOLON_ORIGIN override it." json:"origin,omitempty"`
	Apps    []manifestApp `description:"Applications in this project." json:"apps,omitempty"`
	file    string
	sources []manifestApp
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

func ProjectJSONSchema() ([]byte, error) {
	return reflectSchema(manifestSpec{}, "https://holon.sh/schema/v1/project.schema.json", "Holon project manifest",
		"Field reference for holon.yaml. Declare at least one app. The CLI validates source choices, app names, paths, and references.", nil,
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
	return reflectSchema(struct {
		Meta struct {
			Publisher struct {
				Holon mcpregistry.HolonMetadata `json:"sh.holon,omitempty"`
			} `json:"io.modelcontextprotocol.registry/publisher-provided,omitempty"`
		} `json:"_meta,omitempty"`
	}{}, "https://holon.sh/schema/v1/server.schema.json", "Holon server metadata",
		"Holon publisher metadata in server.json. Standard descriptor fields are defined by the MCP Registry specification.",
		func(r *jsonschema.Reflector) {
			r.AddTypeMapping(mcpregistry.Requirement{}, jsonschema.OneOf(Delegation{}, registryRequirement{}, endpointRequirement{}))
		})
}

func reflectSchema(v any, id, title, desc string, setup func(*jsonschema.Reflector), opts ...func(*jsonschema.ReflectContext)) ([]byte, error) {
	reflector := jsonschema.Reflector{DefaultOptions: []func(*jsonschema.ReflectContext){
		jsonschema.InterceptProp(func(p jsonschema.InterceptPropParams) error {
			if p.Processed && p.PropertySchema.Items != nil {
				return refl.PopulateFieldsFromTags(p.PropertySchema.Items.SchemaOrBool.TypeObject, p.Field.Tag, func(o *refl.FieldsFromTagsOptions) { o.TagPrefix = "items." })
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
	if setup != nil {
		setup(&reflector)
	}
	reflected, err := reflector.Reflect(v, opts...)
	if err != nil {
		return nil, err
	}
	reflected.WithID(id).WithSchema("https://json-schema.org/draft/2020-12/schema").WithTitle(title).WithDescription(desc)
	return json.MarshalIndent(reflected, "", "  ")
}

func readRegularFile(path, label string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file, not a symlink or directory: %s", label, path)
	}
	if limit <= 0 {
		return os.ReadFile(path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return clientutil.ReadLimited(file, limit)
}

func parseManifest(data []byte, file string) (manifestSpec, error) {
	sourceName := scaffold.Relative(file)
	var raw any
	var doc []byte
	p := manifestSpec{file: file}
	err := yaml.Unmarshal(data, &raw)
	if err == nil {
		doc, err = json.Marshal(raw)
	}
	if err == nil {
		err = protocol.DecodeJSONNonNull(doc, &p)
	}
	if err != nil {
		return manifestSpec{}, fmt.Errorf("%s: %w", sourceName, err)
	}
	var errs []string
	check := func(bad bool, msg string) {
		if bad {
			errs = append(errs, msg)
		}
	}
	if _, err := canonicalOrigin(p.Origin); p.Origin != "" && err != nil {
		errs = append(errs, sourceName+": "+err.Error())
	}
	check(len(p.Apps) == 0, sourceName+": apps must contain at least one entry")
	names := map[string]bool{}
	for i := range p.Apps {
		label, a := fmt.Sprintf("%s: apps.%d", sourceName, i), &p.Apps[i]
		check(a.Descriptor != "" && a.Image == "", label+".descriptor requires image")
		check((a.Path == "") == (a.Image == ""), label+": declare exactly one of path or image")
		check(a.Image != "" && !protocol.IsValidDigestImage(a.Image), label+".image must use an explicit registry and sha256 digest")
		check(!protocol.ValidAppName(a.Name), label+".name must be a non-reserved DNS label of at most 49 characters")
		check(a.Name != "" && names[a.Name], fmt.Sprintf("%s.name duplicates '%s'", label, a.Name))
		names[a.Name] = true
		for _, field := range []struct {
			ptr   *string
			label string
		}{{&a.Path, ".path must be a relative directory"}, {&a.Descriptor, ".descriptor must be a relative path"}} {
			if filepath.IsAbs(*field.ptr) {
				errs = append(errs, label+field.label)
			} else if *field.ptr != "" {
				*field.ptr = filepath.Join(filepath.Dir(file), *field.ptr)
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
		if _, dup := lookup[source.Alias]; dup {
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
			name := filepath.Dir(match)
			if !protocol.ValidAppName(name) {
				return nil, fmt.Errorf("invalid app name %q", name)
			}
			abs, err := filepath.Abs(name)
			if err != nil {
				return nil, err
			}
			p.sources = append(p.sources, manifestApp{Name: name, Path: abs})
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
		if _, ok := lookup[app.Name]; !ok {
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
	path, err := filepath.Abs(name)
	if _, statErr := os.Stat(filepath.Join(path, "server.json")); err != nil || statErr != nil {
		return manifestApp{}, fmt.Errorf("unknown app %q", name)
	}
	return manifestApp{Name: name, Path: path}, nil
}

func resolveManifestGraph(ctx context.Context, manifest manifestSpec, deployed []protocol.App, apps ...string) (manifestSpec, error) {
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
		var stored protocol.App
		if idx := slices.IndexFunc(deployed, func(a protocol.App) bool { return !a.Inherited && a.Name == name }); idx >= 0 {
			stored = deployed[idx]
		}
		app.resolved = resolvedApp{App: protocol.App{Name: app.Name, Mount: app.Mount, Image: app.Image, Access: stored.Access, Registries: stored.Registries}}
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
	apps := make([]protocol.App, len(p.Apps))
	for i, app := range p.Apps {
		apps[i] = app.resolved.App
	}
	return apps
}

func readServerDescriptor(path string) (*mcpregistry.Descriptor, error) {
	data, err := readRegularFile(path, "server descriptor", mcpregistry.MaxDescriptorBytes)
	if err != nil {
		return nil, err
	}
	return mcpregistry.ParseLocalDescriptor(data)
}

func snapshotSource(app manifestApp, dest string) (string, error) {
	tlsDir, err := commandenv.TLSDirectory()
	if err != nil {
		return "", err
	}
	if clientutil.PathInside(tlsDir, app.Path) {
		return "", fmt.Errorf("build context for %s must not contain Holon's certificate authority directory", app.Name)
	}
	return typegen.SnapshotSource(app.Name, app.Path, dest)
}

func sourceAppEntry(app manifestApp, root string) (string, error) {
	if _, err := hookartifact.Discover(os.DirFS(root)); err != nil {
		return "", err
	}
	entry, err := typegen.SourceEntry(root)
	if err != nil {
		return "", err
	}
	var pkg typegen.PackageJSON
	if ext := filepath.Ext(entry); ext == ".ts" || ext == ".js" {
		if data, readErr := os.ReadFile(filepath.Join(root, "package.json")); readErr == nil {
			err = json.Unmarshal(data, &pkg)
		} else if !errors.Is(readErr, fs.ErrNotExist) {
			err = readErr
		}
		if err != nil {
			return "", err
		}
	}
	if ext := filepath.Ext(entry); app.resolved.stdio || pkg.Launches() || ext != ".py" && ext != ".ts" && ext != ".js" {
		return "", fmt.Errorf("%s: holon dev and holon deploy run an app from a server.py, server.ts or server.js entry; ship it as an image: app", app.Name)
	}
	return entry, nil
}
