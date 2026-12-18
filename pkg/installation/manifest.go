package installation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/yaml"

	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/scaffold"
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
	access   *protocol.AppAccess
	deployed map[string]protocol.App
}

type secretReference mcpregistry.Value

type resolvedApp struct {
	protocol.App

	pkg        *protocol.RegistrySource
	types      *preparedTypes
	descriptor *mcpregistry.Descriptor
	stdio      bool
	catalogEnv map[string]protocol.Input
	expects    map[string]*typegen.Metadata
}

type manifestApp struct {
	Mount string `description:"Browser path; defaults to /APP. Use / for the origin root." json:"mount,omitempty"`

	Access *protocol.AppAccess `description:"Server and tool authorization: server: {} is public, oauth: {} requires sign-in. Development sessions admit only signed-in developers." json:"access" required:"true"`

	Registries []string `description:"MCP registries that list the app in production, such as https://registry.modelcontextprotocol.io. Omit to list a public app in every registry the installation lists in; [] lists it nowhere." items.maxLength:"2048" json:"registries,omitzero" maxItems:"16" uniqueItems:"true"`

	WellKnown []string `description:"Well-known URIs that an app mounted at / answers itself, by name: oauth-protected-resource is /.well-known/oauth-protected-resource. The installation answers the rest." items.maxLength:"128" items.pattern:"^[a-z0-9]([-._a-z0-9]*[a-z0-9])?$" json:"wellKnown,omitempty" maxItems:"16" uniqueItems:"true"`

	Name string `description:"Unique app DNS label." json:"name,omitempty" required:"true"`

	Image string `description:"SHA-256-pinned OCI image." json:"image,omitempty"`

	Port *int `description:"HTTP port for image apps only; defaults to 3000." json:"port,omitempty" maximum:"65535" minimum:"1"`

	Descriptor string `description:"Image apps only: relative path of the image's server.json, which declares its inputs, egress and the apps it requires." json:"descriptor,omitempty"`

	Path      string                       `description:"Relative source directory."                                              json:"path,omitempty"`
	Arguments map[string]mcpregistry.Value `description:"Argument literals, or secrets named for the input (--api-key: API_KEY)." json:"arguments,omitempty"`
	registry  *protocol.RegistryRef
	remote    string
	resolved  resolvedApp
}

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
		label := fmt.Sprintf("%s: apps.%d", sourceName, i)
		a := &p.Apps[i]
		if a.Port != nil && a.Image == "" {
			errs = append(errs, label+".port requires image")
		}
		if a.Descriptor != "" && a.Image == "" {
			errs = append(errs, label+".descriptor requires image")
		}
		if err := protocol.ValidateAccess(a.Access); err != nil {
			errs = append(errs, label+": "+err.Error())
		}
		if err := protocol.ValidateRegistries(a.Registries); err != nil {
			errs = append(errs, label+".registries: "+err.Error())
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
		if filepath.IsAbs(a.Path) {
			errs = append(errs, label+".path must be a relative directory")
		} else if a.Path != "" {
			a.Path = filepath.Join(filepath.Dir(file), a.Path)
		}
		if filepath.IsAbs(a.Descriptor) {
			errs = append(errs, label+".descriptor must be a relative path")
		} else if a.Descriptor != "" {
			a.Descriptor = filepath.Join(filepath.Dir(file), a.Descriptor)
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
		if lookup[source.Alias] != nil {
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
		p.sources = append(p.sources, app)
		lookup[app.Name] = &p.sources[len(p.sources)-1]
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

type manifestAppLookup map[string]*manifestApp

func (p manifestSpec) appLookup() manifestAppLookup {
	lookup := make(manifestAppLookup, len(p.Apps)+len(p.sources))
	for _, apps := range [][]manifestApp{p.Apps, p.sources} {
		for i := range apps {
			app := &apps[i]
			if lookup[app.Name] == nil {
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
	if app := lookup[name]; app != nil {
		return *app, nil
	}
	path, err := filepath.Abs(name)
	if _, statErr := os.Stat(filepath.Join(path, "server.json")); err != nil || statErr != nil {
		return manifestApp{}, fmt.Errorf("unknown app %q", name)
	}
	return manifestApp{Name: name, Path: path}, nil
}
