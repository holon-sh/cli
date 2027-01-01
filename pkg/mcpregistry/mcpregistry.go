package mcpregistry

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/holon-sh/cli/internal/clientutil"
	wire "github.com/holon-sh/protocol"
)

const (
	Schema             = "https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json"
	PublisherMetadata  = "io.modelcontextprotocol.registry/publisher-provided"
	MaxDescriptorBytes = 1 << 20
)

var (
	camelBoundary   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	nonAlphanumeric = regexp.MustCompile(`[^A-Z0-9]+`)
)

type Descriptor struct {
	Icons       []wire.Icon `json:"icons,omitempty"`
	Name        string      `json:"name"`
	Title       string      `json:"title"`
	Version     string      `json:"version"`
	Description string      `json:"description"`
	WebsiteURL  string      `json:"websiteUrl"`
	Repository  struct {
		URL    string `json:"url"`
		Source string `json:"source"`
	} `json:"repository"`
	Remotes       []Transport `json:"remotes"`
	Packages      []Package   `json:"packages"`
	HolonMetadata `json:"-"`
}

type HolonMetadata struct {
	Requires  map[string]Requirement `json:"requires,omitempty" jsonschema:"Dependencies keyed by app name. In a project each is the project's app of that name, and {} is enough; {} also names an app the project does not declare that holon dev and holon deploy find on the installation. Outside a project, a published name and version or a url names the server."`
	Bindings  []string               `json:"bindings,omitempty" jsonschema:"Apps this server receives runtime credentials and egress from through their bind and unbind tools, by app name."`
	Egress    wire.Egress            `json:"egress,omitzero" jsonschema:"Outbound TCP destinations: DNS names or IP addresses; {NAME} is a non-secret input."`
	WellKnown []string               `json:"wellKnown,omitempty" jsonschema:"Well-known URIs that an app mounted at / answers itself, by name: oauth-protected-resource is /.well-known/oauth-protected-resource. The installation answers the rest."`
}

type Requirement struct {
	wire.RegistryRef
	URL    string `json:"url,omitempty"`
	MayAct bool   `json:"mayAct,omitempty"`
}

func (r Requirement) Validate() error {
	switch {
	case r.URL != "" && r.RegistryRef != (wire.RegistryRef{}):
		return errors.New("a url names the server; leave out name, version and registry")
	case r.URL != "":
		return ValidateEndpoint(r.URL)
	case r.RegistryRef != (wire.RegistryRef{}):
		return r.RegistryRef.Validate()
	}
	return nil
}

func ValidateEndpoint(location string) error {
	u, err := url.Parse(location)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" {
		return errors.New("MCP URL must be an HTTP(S) URL without credentials or a fragment")
	}
	return nil
}

type Package struct {
	Version          string            `json:"version"`
	RegistryType     string            `json:"registryType"`
	RegistryBaseURL  string            `json:"registryBaseUrl"`
	Identifier       string            `json:"identifier"`
	Transport        Transport         `json:"transport"`
	Environment      []DescriptorInput `json:"environmentVariables"`
	RuntimeArguments []DescriptorInput `json:"runtimeArguments"`
	PackageArguments []DescriptorInput `json:"packageArguments"`
}

type Transport struct {
	Type      string                 `json:"type"`
	URL       string                 `json:"url"`
	Headers   []DescriptorInput      `json:"headers"`
	Variables map[string]InputFields `json:"variables"`
}

type InputFields wire.Input

type DescriptorInput struct {
	InputFields
	Description string                 `json:"description"`
	Name        string                 `json:"name"`
	Type        string                 `json:"type"`
	ValueHint   string                 `json:"valueHint"`
	Variables   map[string]InputFields `json:"variables"`
}

func (d *Descriptor) StreamableRemote() string {
	if i := slices.IndexFunc(d.Remotes, func(r Transport) bool { return r.Type == "streamable-http" }); i >= 0 {
		return d.Remotes[i].URL
	}
	return ""
}

func (d *Descriptor) Declare(runtime *wire.BuildRuntime) {
	runtime.Icons, runtime.Egress, runtime.MayAct = d.Icons, d.Egress, nil
	runtime.Requires = slices.Sorted(maps.Keys(d.Requires))
	for _, name := range runtime.Requires {
		if d.Requires[name].MayAct {
			runtime.MayAct = append(runtime.MayAct, name)
		}
	}
	runtime.Bindings = slices.Sorted(slices.Values(d.Bindings))
}

func (d *Descriptor) ResolvePackage(runtime *wire.BuildRuntime, fromRegistry bool) (Package, error) {
	var pkg Package
	var port int
	if len(d.Packages) != 0 || fromRegistry {
		var selection wire.PackageSelection
		if !fromRegistry {
			selection.RegistryType = "oci"
		}
		var err error
		if pkg, err = SelectPackage(d, selection); err == nil {
			port, err = pkg.Port()
		}
		if err != nil {
			return Package{}, err
		}
	}
	catalog, err := pkg.App()
	if err == nil {
		err = d.Egress.Validate(catalog.Env)
	}
	if err != nil {
		return Package{}, err
	}
	runtime.Env, runtime.EnvTemplates, runtime.Args, runtime.Port = catalog.Env, catalog.EnvTemplates, catalog.Args, int32(cmp.Or(port, 3000))
	return pkg, nil
}

func ParseDescriptor(data []byte) (*Descriptor, error) { return parseDescriptor(data, false) }

// ReadDescriptor reads the server.json at file, which must be a regular file.
func ReadDescriptor(file string) (*Descriptor, error) {
	data, err := clientutil.ReadRegularFile(file, "server descriptor", MaxDescriptorBytes)
	if err != nil {
		return nil, err
	}
	return parseDescriptor(data, true)
}

// document is a server.json, whose publisher metadata has what the server declares to Holon.
type document[Declared any] struct {
	Schema string `json:"$schema"`
	Descriptor
	Meta struct {
		Publisher struct {
			Holon Declared `json:"sh.holon"`
		} `json:"io.modelcontextprotocol.registry/publisher-provided"`
	} `json:"_meta"`
}

func parseDescriptor(data []byte, strict bool) (*Descriptor, error) {
	var raw document[json.RawMessage]
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode server.json: %w", err)
	}
	d := &raw.Descriptor
	if ext := raw.Meta.Publisher.Holon; ext != nil {
		if err := jsonv2.Unmarshal(ext, &d.HolonMetadata, jsonv2.RejectUnknownMembers(strict)); err != nil {
			return d, fmt.Errorf("sh.holon metadata: %w", err)
		}
	}
	return d.Valid()
}

// Valid returns d, and an error if what it declares to Holon is invalid.
func (d *Descriptor) Valid() (*Descriptor, error) {
	if err := (wire.RegistryRef{Name: d.Name, Version: d.Version}).Validate(); err != nil {
		return d, err
	}
	for name, ref := range d.Requires {
		if !wire.ValidAppName(name) {
			return d, fmt.Errorf("dependency name %q must produce a valid endpoint environment variable", name)
		}
		if err := ref.Validate(); err != nil {
			return d, fmt.Errorf("dependency %s: %w", name, err)
		}
	}
	if len(d.Bindings) > 64 || !wire.ValidAppNames(d.Bindings) {
		return d, fmt.Errorf("sh.holon metadata: bindings %q must be at most 64 different, valid app names", d.Bindings)
	}
	return d, nil
}

func (spec DescriptorInput) Parse() (wire.Input, map[string]wire.Input, error) {
	input := wire.Input(spec.InputFields)
	if input.Value == nil || len(spec.Variables) == 0 {
		return input, nil, input.Validate()
	}
	variables, err := Variables(*input.Value, spec.Variables, spec.IsRequired)
	return wire.Input{Value: input.Value}, variables, err
}

func Variables(template string, declared map[string]InputFields, required bool) (map[string]wire.Input, error) {
	variables := map[string]wire.Input{}
	for _, name := range wire.TemplateInputs(template) {
		v, ok := declared[name]
		if !ok {
			return nil, fmt.Errorf("template variable %s is undeclared", name)
		}
		v.IsRequired = v.IsRequired || required
		variables[name] = wire.Input(v)
	}
	return variables, nil
}

func Fetch(ctx context.Context, httpClient *http.Client, ref wire.RegistryRef) (*Descriptor, error) {
	client := *cmp.Or(httpClient, &http.Client{Timeout: 30 * time.Second})
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many MCP registry redirects")
		}
		return wire.ValidateRegistry(req.URL.String())
	}
	address := ref.RegistryURL() + "/v0.1/servers/" + url.PathEscape(ref.Name) + "/versions/" + url.PathEscape(ref.Version)
	data, err := clientutil.Get(ctx, &client, address, MaxDescriptorBytes)
	if err != nil {
		return nil, err
	}
	var record struct{ Server json.RawMessage }
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	d, err := ParseDescriptor(record.Server)
	if err != nil {
		return nil, err
	}
	if d.Name != ref.Name || d.Version != ref.Version {
		return nil, errors.New("MCP registry returned a different server name or version")
	}
	return d, nil
}

// Document returns the server.json that declares d.
func (d *Descriptor) Document() ([]byte, error) {
	declared := document[HolonMetadata]{Schema: Schema, Descriptor: *d}
	declared.Meta.Publisher.Holon = d.HolonMetadata
	return jsonv2.Marshal(declared, jsonv2.OmitZeroStructFields(true))
}

// Publish adds server, a server.json, with image as its OCI package to registry, signed in as the GitHub Actions job that this
// runs in.
func Publish(ctx context.Context, registry string, server []byte, image string) error {
	if err := wire.ValidateRegistry(registry); err != nil {
		return err
	}
	var published struct {
		Packages []struct {
			RegistryType string         `json:"registryType"`
			Identifier   string         `json:"identifier"`
			Rest         jsontext.Value `json:",embed"`
		} `json:"packages"`
		Rest jsontext.Value `json:",embed"`
	}
	if err := jsonv2.Unmarshal(server, &published); err != nil {
		return err
	}
	for i := range published.Packages {
		if p := &published.Packages[i]; p.RegistryType == "oci" {
			p.Identifier = image
		}
	}
	server, err := jsonv2.Marshal(published)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	origin, _ := url.Parse(registry)
	identity, err := clientutil.GitHubToken(ctx, client, origin.Scheme+"://"+origin.Host)
	if err != nil {
		return err
	}
	login, _ := json.Marshal(map[string]string{"oidc_token": identity})
	var session struct {
		Token string `json:"registry_token"`
	}
	if err := clientutil.SendJSON(ctx, client, http.MethodPost, origin.JoinPath("v0/auth/github-oidc").String(), "", login, &session); err != nil {
		return err
	}
	if session.Token == "" {
		return fmt.Errorf("%s answered the sign-in without a registry_token", registry)
	}
	return clientutil.SendJSON(ctx, client, http.MethodPost, origin.JoinPath("v0/publish").String(), session.Token, server, &struct{}{})
}

func BuildRecord(app wire.App, d *Descriptor) wire.BuildRecord {
	record := wire.BuildRecord{SchemaVersion: 1, AppName: app.Name, Runtime: app.BuildRuntime, UnsupportedReasons: []string{}}
	if app.OAuth != nil {
		record.UnsupportedReasons = append(record.UnsupportedReasons, "This build requires deployment OAuth configuration; deploy it with the CLI.")
	}
	if d != nil {
		record.ServerName, record.ServerVersion, record.Title, record.Description = d.Name, d.Version, d.Title, d.Description
	}
	return record
}

func MergeInputs(env, inputs map[string]wire.Input) error {
	for name, input := range inputs {
		if !wire.ValidEnvName(name) {
			return fmt.Errorf("invalid environment name %q", name)
		}
		if err := input.Validate(); err != nil {
			return err
		}
		if prior, exists := env[name]; exists {
			required := prior.IsRequired || input.IsRequired
			prior.IsRequired, input.IsRequired = false, false
			if !reflect.DeepEqual(prior, input) {
				return fmt.Errorf("input %s conflicts with environment input", name)
			}
			input.IsRequired = required
		}
		env[name] = input
	}
	return nil
}

func SelectPackage(d *Descriptor, selection wire.PackageSelection) (Package, error) {
	var match *Package
	for i := range d.Packages {
		pkg := &d.Packages[i]
		if !slices.Contains([]string{"oci", "npm", "pypi"}, pkg.RegistryType) ||
			selection.RegistryType != "" && selection.RegistryType != pkg.RegistryType ||
			selection.Identifier != "" && selection.Identifier != pkg.Identifier {
			continue
		}
		if match != nil {
			return Package{}, errors.New("ambiguous package: the server publishes more than one matching OCI, npm or PyPI package")
		}
		match = pkg
	}
	if match != nil {
		return *match, nil
	}
	var remotes []string
	for _, remote := range d.Remotes {
		if remote.Type == "streamable-http" && !slices.Contains(remotes, remote.URL) {
			if _, err := wire.RemoteURL(remote.URL); err == nil {
				remotes = append(remotes, remote.URL)
			}
		}
	}
	msg := "server publishes no matching OCI, npm or PyPI package"
	if len(remotes) != 0 {
		msg += "; for its remote endpoint, name it as APP=" + strings.Join(remotes, " or ")
	}
	return Package{}, errors.New(msg)
}

func (p Package) Port() (int, error) {
	if len(p.Transport.Headers) != 0 {
		return 0, errors.New("package HTTP headers are unsupported")
	}
	if p.Transport.Type == "stdio" {
		return 3000, nil
	}
	if p.Transport.Type != "streamable-http" {
		return 0, errors.New("package transport.type must be stdio or streamable-http")
	}
	raw, _ := wire.Expand(p.Transport.URL, func(name string) (string, bool) {
		for _, spec := range slices.Concat(p.Environment, p.PackageArguments) {
			if spec.Name == name || spec.ValueHint == name {
				if v := cmp.Or(spec.Value, spec.Default); v != nil {
					return *v, true
				}
				return "", false
			}
		}
		return "", false
	})
	if u, err := url.Parse(raw); err == nil && raw == "http://"+u.Host+"/mcp" {
		if port, _ := strconv.Atoi(u.Port()); wire.ValidPort(port) {
			return port, nil
		}
	}
	return 0, errors.New("package transport.url must be http://HOST:PORT/mcp with a port between 1 and 65535")
}

func (p Package) App() (wire.App, error) {
	env, templates, specs := map[string]wire.Input{}, map[string]string{}, slices.Clone(p.Environment)
	for _, spec := range p.RuntimeArguments {
		if spec.Value != nil && (spec.Name == "-e" || spec.Name == "--env") && !slices.Contains([]string{"npm", "pypi"}, p.RegistryType) {
			if name, value, assigns := strings.Cut(*spec.Value, "="); assigns {
				specs = append(specs, DescriptorInput{Value: &value, IsRequired: spec.IsRequired, Name: name, Variables: spec.Variables})
			}
		}
	}
	for _, spec := range specs {
		input, variables, err := spec.Parse()
		if err == nil && variables == nil {
			err = MergeInputs(env, map[string]wire.Input{spec.Name: input})
		} else if err == nil {
			templates[spec.Name] = *input.Value
			if err = MergeInputs(env, variables); err == nil && !wire.ValidEnvName(spec.Name) {
				err = fmt.Errorf("invalid environment name %q", spec.Name)
			}
		}
		if err != nil {
			return wire.App{}, err
		}
	}
	args := []wire.Template{}
	for index, spec := range p.PackageArguments {
		input, variables, err := spec.Parse()
		if err == nil {
			err = MergeInputs(env, variables)
		}
		if err != nil {
			return wire.App{}, err
		}
		id := spec.ValueHint
		switch spec.Type {
		case "named":
			if spec.Name == "" || !wire.ValidInputValue(spec.Name) {
				return wire.App{}, errors.New("named package argument requires a valid name")
			}
			id = spec.Name
		case "positional":
			if !wire.ValidInputValue(id) || input.Value == nil && id == "" {
				return wire.App{}, errors.New("configurable positional argument requires valueHint")
			}
		default:
			return wire.App{}, errors.New("package argument type must be named or positional")
		}
		separate, value := spec.Type == "named" && !strings.HasPrefix(spec.Name, "--"), ""
		if input.Value != nil {
			value = *input.Value
		} else {
			key := strings.Trim(nonAlphanumeric.ReplaceAllString(strings.ToUpper(camelBoundary.ReplaceAllString(id, "${1}_${2}")), "_"), "_")
			if _, exists := env[key]; exists || !wire.ValidEnvName(key) {
				return wire.App{}, fmt.Errorf("argument %s must convert to a unique environment name, not %q", id, key)
			}
			input.IsRequired = input.IsRequired || separate || spec.Type == "positional" && index != len(p.PackageArguments)-1
			env[key], value = input, "{"+key+"}"
		}
		switch {
		case spec.Type == "positional":
			args = append(args, value)
		case separate:
			args = append(args, spec.Name, value)
		default:
			args = append(args, spec.Name+"="+value)
		}
	}
	if !wire.ValidArgs(env, args) || !wire.ValidEnvTemplates(env, templates) {
		return wire.App{}, errors.New("package args and environment templates must be single-line text naming declared inputs")
	}
	return wire.App{Env: env, EnvTemplates: templates, Args: args}, nil
}
