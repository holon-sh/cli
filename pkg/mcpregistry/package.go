package mcpregistry

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"k8s.io/utils/ptr"

	"github.com/holon-sh/protocol"
)

type RunConfig struct {
	Args []string
	Env  map[string]Value
}

// SelectPackage returns the one OCI, npm or PyPI package in d that matches selection,
// whose empty fields match any package.
func SelectPackage(d *Descriptor, selection protocol.PackageSelection) (Package, error) {
	var match *Package
	for i := range d.Packages {
		pkg := &d.Packages[i]
		if !slices.Contains([]string{"oci", "npm", "pypi"}, pkg.RegistryType) ||
			selection.RegistryType != "" && selection.RegistryType != pkg.RegistryType ||
			selection.Identifier != "" && selection.Identifier != pkg.Identifier {
			continue
		}
		if match != nil {
			return Package{}, errors.New("ambiguous package; select one with registry.package and its published identifier")
		}
		match = pkg
	}
	if match != nil {
		return *match, nil
	}

	var remotes []string
	seen := map[string]bool{}
	for _, remote := range d.Remotes {
		if remote.Type != "streamable-http" || seen[remote.URL] {
			continue
		}
		if _, err := protocol.RemoteURL(remote.URL); err == nil {
			seen[remote.URL] = true
			remotes = append(remotes, remote.URL)
		}
	}
	if len(remotes) != 0 {
		return Package{}, fmt.Errorf("server publishes no matching OCI, npm or PyPI package; for its remote endpoint, declare the app with remote.url %s", strings.Join(remotes, " or "))
	}
	return Package{}, errors.New("server publishes no matching OCI, npm or PyPI package")
}

func (p Package) environmentInputs() (map[string]protocol.Input, map[string]string, error) {
	inputs, templates := map[string]protocol.Input{}, map[string]string{}
	specs := slices.Clone(p.Environment)
	for _, spec := range p.RuntimeArguments {
		name, value, assigns := strings.Cut(ptr.Deref(spec.Value, ""), "=")
		if (spec.Name == "-e" || spec.Name == "--env") && assigns && !slices.Contains([]string{"npm", "pypi"}, p.RegistryType) {
			specs = append(specs, DescriptorInput{
				InputFields: InputFields{Value: &value, IsRequired: spec.IsRequired}, Name: name, Variables: spec.Variables,
			})
		}
	}
	for _, spec := range specs {
		input, variables, err := spec.Parse()
		switch {
		case err != nil:
		case variables == nil:
			err = mergeInput(inputs, spec.Name, input)
		default:
			templates[spec.Name] = *input.Value
			err = cmp.Or(MergeInputs(inputs, variables), validEnvironmentName(spec.Name))
		}
		if err != nil {
			return nil, nil, err
		}
	}
	return inputs, templates, nil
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
	raw, _ := protocol.Expand(p.Transport.URL, p.publishedValue)
	if u, err := url.Parse(raw); err == nil && raw == "http://"+u.Host+"/mcp" {
		if port, _ := strconv.Atoi(u.Port()); protocol.ValidPort(port) {
			return port, nil
		}
	}
	return 0, errors.New("package transport.url must be http://HOST:PORT/mcp with a port between 1 and 65535")
}

func (p Package) publishedValue(name string) (string, bool) {
	for _, spec := range slices.Concat(p.Environment, p.PackageArguments) {
		if spec.Name == name || spec.ValueHint == name {
			value := cmp.Or(spec.Value, spec.Default)
			return ptr.Deref(value, ""), value != nil
		}
	}
	return "", false
}

func (p Package) App(values map[string]Value, run RunConfig) (protocol.App, error) {
	env, templates, err := p.environmentInputs()
	if err != nil {
		return protocol.App{}, err
	}
	args := []protocol.Template{}
	used := map[string]bool{}
	for index, spec := range p.PackageArguments {
		input, variables, err := spec.Parse()
		if err == nil {
			err = MergeInputs(env, variables)
		}
		if err != nil {
			return protocol.App{}, err
		}
		id := spec.ValueHint
		switch spec.Type {
		case "named":
			if spec.Name == "" || !protocol.ValidInputValue(spec.Name) {
				return protocol.App{}, errors.New("named package argument requires a valid name")
			}
			id = spec.Name
		case "positional":
			if !protocol.ValidInputValue(id) || input.Value == nil && id == "" {
				return protocol.App{}, errors.New("configurable positional argument requires valueHint")
			}
		default:
			return protocol.App{}, errors.New("package argument type must be named or positional")
		}
		separate := spec.Type == "named" && !strings.HasPrefix(spec.Name, "--")
		value := ptr.Deref(input.Value, "")
		if input.Value == nil {
			key := argumentInput(id)
			if _, exists := env[key]; exists || !protocol.ValidEnvName(key) {
				return protocol.App{}, fmt.Errorf("argument %s must convert to a unique environment name, not %q", id, key)
			}
			used[id] = true
			input.IsRequired = input.IsRequired || separate || spec.Type == "positional" && index != len(p.PackageArguments)-1
			env[key] = input
			if bound, supplied := values[id]; supplied {
				switch {
				case bound.Value != nil && input.IsSecret:
					err = errors.New("input requires a secret reference, not a literal")
				case bound.Value != nil && !protocol.ValidInputValue(*bound.Value):
					err = errors.New("input must be single-line text without NUL characters")
				case bound.Value != nil:
					env[key] = protocol.Input{Value: bound.Value}
				case !input.IsSecret:
					err = errors.New("secret references require isSecret in their declaration")
				case bound.Secret != key:
					err = fmt.Errorf("secret reference must name the input %s", key)
				}
				if err != nil {
					return protocol.App{}, fmt.Errorf("argument %s: %w", id, err)
				}
			}
			value = "{" + key + "}"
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
	for name, value := range run.Env {
		if value.Secret != "" && value.Secret != name {
			return protocol.App{}, fmt.Errorf("run.env.%s secret key must match the environment name", name)
		}
		input := protocol.Input{Value: value.Value, IsSecret: value.Secret != "", IsRequired: value.Secret != ""}
		if err := mergeInput(env, name, input); err != nil {
			return protocol.App{}, fmt.Errorf("run.env.%s: %w", name, err)
		}
	}
	args = append(args, run.Args...)
	for id := range values {
		if !used[id] {
			return protocol.App{}, fmt.Errorf("unknown argument %s", id)
		}
	}
	if !protocol.ValidArgs(env, args) || !protocol.ValidEnvTemplates(env, templates) {
		return protocol.App{}, errors.New("package args and environment templates must be single-line text naming declared inputs")
	}
	return protocol.App{Env: env, EnvTemplates: templates, Args: args}, nil
}

func argumentInput(id string) string {
	return strings.Trim(nonAlphanumeric.ReplaceAllString(strings.ToUpper(camelBoundary.ReplaceAllString(id, "${1}_${2}")), "_"), "_")
}

var (
	camelBoundary   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	nonAlphanumeric = regexp.MustCompile(`[^A-Z0-9]+`)
)
