package mcpregistry

import (
	"cmp"
	"context"
	"encoding/json"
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
		URL string `json:"url"`
	} `json:"repository"`
	Remotes  []Transport `json:"remotes"`
	Packages []Package   `json:"packages"`
	Meta     struct {
		Publisher struct {
			Holon json.RawMessage `json:"sh.holon"`
		} `json:"io.modelcontextprotocol.registry/publisher-provided"`
	} `json:"_meta"`
	HolonMetadata `json:"-"`
}

type HolonMetadata struct {
	Requires  map[string]Requirement `description:"Dependencies keyed by app name. In a project each is the project's app of that name, and {} is enough; {} also names an app the project does not declare that holon dev and holon deploy find on the installation. Outside a project, a published name and version or a url names the server." json:"requires"`
	Egress    wire.Egress            `description:"Outbound TCP destinations: DNS names or IP addresses; {NAME} is a non-secret input." json:"egress,omitzero" nullable:"false"`
	Reach     wire.Reach             `description:"How far the calls this server makes for a person go: without it, the apps it requires; person asks each person to let it act as them on any app they can use." enum:"person" json:"reach,omitempty"`
	WellKnown []string               `description:"Well-known URIs that an app mounted at / answers itself, by name: oauth-protected-resource is /.well-known/oauth-protected-resource. The installation answers the rest." items.maxLength:"128" items.pattern:"^[a-z0-9]([-._a-z0-9]*[a-z0-9])?$" json:"wellKnown,omitempty" maxItems:"16" uniqueItems:"true"`
}

// Requirement is one sh.holon.requires entry: empty, a published name and version, or a URL.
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

func (d *Descriptor) StreamableRemote() string {
	for _, remote := range d.Remotes {
		if remote.Type == "streamable-http" {
			return remote.URL
		}
	}
	return ""
}

func (d *Descriptor) Declare(runtime *wire.BuildRuntime) {
	runtime.Icons, runtime.Egress, runtime.Reach = d.Icons, d.Egress, d.Reach
	runtime.Requires = slices.Sorted(maps.Keys(d.Requires))
	runtime.MayAct = nil
	for _, name := range runtime.Requires {
		if d.Requires[name].MayAct {
			runtime.MayAct = append(runtime.MayAct, name)
		}
	}
}

func ParseDescriptor(data []byte) (*Descriptor, error)      { return parseDescriptor(data, false) }
func ParseLocalDescriptor(data []byte) (*Descriptor, error) { return parseDescriptor(data, true) }

func parseDescriptor(data []byte, strict bool) (*Descriptor, error) {
	var d Descriptor
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, fmt.Errorf("decode server.json: %w", err)
	}
	if err := (wire.RegistryRef{Name: d.Name, Version: d.Version}).Validate(); err != nil {
		return &d, err
	}
	if ext := d.Meta.Publisher.Holon; ext != nil {
		if err := jsonv2.Unmarshal(ext, &d.HolonMetadata, jsonv2.RejectUnknownMembers(strict)); err != nil {
			return &d, fmt.Errorf("sh.holon metadata: %w", err)
		}
		if d.Reach != "" && d.Reach != wire.ReachPerson {
			return &d, fmt.Errorf("sh.holon metadata: reach %q is not %q", d.Reach, wire.ReachPerson)
		}
	}
	for name, ref := range d.Requires {
		if !wire.ValidAppName(name) {
			return &d, fmt.Errorf("dependency name %q must produce a valid endpoint environment variable", name)
		}
		if err := ref.Validate(); err != nil {
			return &d, fmt.Errorf("dependency %s: %w", name, err)
		}
	}
	return &d, nil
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
	var record struct {
		Server json.RawMessage `json:"server"`
	}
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

func BuildRecord(app wire.App, d *Descriptor) wire.BuildRecord {
	record := wire.BuildRecord{SchemaVersion: 1, AppName: app.Name, Runtime: app.BuildRuntime, UnsupportedReasons: []string{}}
	record.Runtime.Env = map[string]wire.Input{}
	maps.Copy(record.Runtime.Env, app.Env)
	if app.OAuth != nil {
		record.UnsupportedReasons = append(record.UnsupportedReasons, "This build requires deployment OAuth configuration; deploy it with the CLI.")
	}
	if d != nil {
		record.ServerName, record.ServerVersion, record.Title, record.Description = d.Name, d.Version, d.Title, d.Description
	}
	return record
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

func validEnvironmentName(name string) error {
	if !wire.ValidEnvName(name) {
		return fmt.Errorf("invalid environment name %q", name)
	}
	return nil
}

func mergeInput(env map[string]wire.Input, name string, input wire.Input) error {
	if err := cmp.Or(validEnvironmentName(name), input.Validate()); err != nil {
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
	return nil
}

func MergeInputs(env, inputs map[string]wire.Input) error {
	for name, input := range inputs {
		if err := mergeInput(env, name, input); err != nil {
			return err
		}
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
	seen := map[string]bool{}
	for _, remote := range d.Remotes {
		if remote.Type == "streamable-http" && !seen[remote.URL] {
			if _, err := wire.RemoteURL(remote.URL); err == nil {
				seen[remote.URL] = true
				remotes = append(remotes, remote.URL)
			}
		}
	}
	message := "server publishes no matching OCI, npm or PyPI package"
	if len(remotes) != 0 {
		message += "; for its remote endpoint, name it as APP=" + strings.Join(remotes, " or ")
	}
	return Package{}, errors.New(message)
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
				if value := cmp.Or(spec.Value, spec.Default); value != nil {
					return *value, true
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
	env, templates := map[string]wire.Input{}, map[string]string{}
	specs := slices.Clone(p.Environment)
	if p.RegistryType != "npm" && p.RegistryType != "pypi" {
		for _, spec := range p.RuntimeArguments {
			if spec.Value != nil && (spec.Name == "-e" || spec.Name == "--env") {
				if name, value, ok := strings.Cut(*spec.Value, "="); ok {
					specs = append(specs, DescriptorInput{InputFields: InputFields{Value: &value, IsRequired: spec.IsRequired}, Name: name, Variables: spec.Variables})
				}
			}
		}
	}
	for _, spec := range specs {
		input, variables, err := spec.Parse()
		switch {
		case err != nil:
		case variables == nil:
			err = mergeInput(env, spec.Name, input)
		default:
			templates[spec.Name] = *input.Value
			err = cmp.Or(MergeInputs(env, variables), validEnvironmentName(spec.Name))
		}
		if err != nil {
			return wire.App{}, err
		}
	}
	args := []wire.Template{}
	for index, spec := range p.PackageArguments {
		input, variables, err := spec.Parse()
		if err = cmp.Or(err, MergeInputs(env, variables)); err != nil {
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
