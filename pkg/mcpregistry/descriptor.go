package mcpregistry

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"

	wire "github.com/holon-sh/protocol"
)

const (
	PublisherMetadata  = "io.modelcontextprotocol.registry/publisher-provided"
	MaxDescriptorBytes = 1 << 20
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
	Requires  map[string]Requirement `json:"-"`
	MayAct    []string               `json:"-"`
	Egress    wire.Egress            `json:"-"`
	Reach     wire.Reach             `json:"-"`
	WellKnown []string               `json:"-"`
}

type HolonMetadata struct {
	Requires map[string]Requirement `description:"Dependencies keyed by app name. In a project each is the project's app of that name, and {} is enough; {} also names an app the project does not declare that holon dev and holon deploy find on the installation. Outside a project, a published name and version or a url names the server." json:"requires"`

	Egress wire.Egress `description:"Outbound TCP destinations: DNS names or IP addresses; {NAME} is a non-secret input." json:"egress,omitzero" nullable:"false"`

	Reach wire.Reach `description:"How far the calls this server makes for a person go: without it, the apps it requires; person asks each person to let it act as them on any app they can use." enum:"person" json:"reach,omitempty"`

	WellKnown []string `description:"Well-known URIs that an app mounted at / answers itself, by name: oauth-protected-resource is /.well-known/oauth-protected-resource. The installation answers the rest." items.maxLength:"128" items.pattern:"^[a-z0-9]([-._a-z0-9]*[a-z0-9])?$" json:"wellKnown,omitempty" maxItems:"16" uniqueItems:"true"`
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

// StreamableRemote is the URL of the record's first streamable-http remote, or "" without one.
func (d *Descriptor) StreamableRemote() string {
	for _, remote := range d.Remotes {
		if remote.Type == "streamable-http" {
			return remote.URL
		}
	}
	return ""
}

func (d *Descriptor) Declare(runtime *wire.BuildRuntime) {
	runtime.Icons, runtime.Egress, runtime.MayAct, runtime.Reach = d.Icons, d.Egress, d.MayAct, d.Reach
	runtime.Requires = slices.Sorted(maps.Keys(d.Requires))
}

// ParseDescriptor reads a server.json published by someone else, such as a registry record. It
// ignores sh.holon members this version doesn't know, because published versions are immutable
// and may come from a newer Holon.
func ParseDescriptor(data []byte) (*Descriptor, error) {
	return parseDescriptor(data, func(data []byte, target any) error { return jsonv2.Unmarshal(data, target) })
}

// ParseLocalDescriptor reads a server.json the user maintains, rejecting unknown sh.holon members so
// that typos fail.
func ParseLocalDescriptor(data []byte) (*Descriptor, error) {
	return parseDescriptor(data, wire.DecodeJSONStrict)
}

func parseDescriptor(data []byte, decode func([]byte, any) error) (*Descriptor, error) {
	var descriptor Descriptor
	if err := json.Unmarshal(data, &descriptor); err != nil {
		return nil, fmt.Errorf("decode server.json: %w", err)
	}
	if err := (wire.RegistryRef{Name: descriptor.Name, Version: descriptor.Version}).Validate(); err != nil {
		return &descriptor, err
	}
	if extension := descriptor.Meta.Publisher.Holon; extension != nil {
		var holon HolonMetadata
		if err := decode(extension, &holon); err != nil {
			return &descriptor, fmt.Errorf("sh.holon metadata: %w", err)
		}
		if holon.Reach != "" && holon.Reach != wire.ReachPerson {
			return &descriptor, fmt.Errorf("sh.holon metadata: reach %q is not %q", holon.Reach, wire.ReachPerson)
		}
		descriptor.Requires, descriptor.Egress, descriptor.Reach, descriptor.WellKnown = holon.Requires, holon.Egress, holon.Reach, holon.WellKnown
	}
	for name, ref := range descriptor.Requires {
		if !wire.ValidAppName(name) {
			return &descriptor, fmt.Errorf("dependency name %q must produce a valid endpoint environment variable", name)
		}
		if err := ref.Validate(); err != nil {
			return &descriptor, fmt.Errorf("dependency %s: %w", name, err)
		}
		if ref.MayAct {
			descriptor.MayAct = append(descriptor.MayAct, name)
		}
		descriptor.Requires[name] = Requirement{RegistryRef: ref.RegistryRef, URL: ref.URL}
	}
	slices.Sort(descriptor.MayAct)
	return &descriptor, nil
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
		variable, ok := declared[name]
		if !ok {
			return nil, fmt.Errorf("template variable %s is undeclared", name)
		}
		variable.IsRequired = variable.IsRequired || required
		variables[name] = wire.Input(variable)
	}
	return variables, nil
}
