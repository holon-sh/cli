package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/holon-sh/cli/pkg/scaffold"
	"github.com/holon-sh/protocol"
)

type Spec struct {
	Origin string `json:"origin,omitempty" yaml:"origin,omitempty" jsonschema:"Installation this project runs on, such as acme.holon.tools. --origin and HOLON_ORIGIN override it."`
	Apps   []App  `json:"apps,omitempty" yaml:"apps,omitempty" jsonschema:"Applications in this project."`
}

type App struct {
	Mount      string `json:"mount,omitempty" yaml:"mount,omitempty" jsonschema:"Browser path; defaults to /APP. Use / for the origin root."`
	Name       string `json:"name" yaml:"name" jsonschema:"Unique app DNS label."`
	Image      string `json:"image,omitempty" yaml:"image,omitempty" jsonschema:"SHA-256-pinned OCI image."`
	Descriptor string `json:"descriptor,omitempty" yaml:"descriptor,omitempty" jsonschema:"Image apps only: relative path of the image's server.json, which declares its inputs, egress and the apps it requires."`
	Path       string `json:"path,omitempty" yaml:"path,omitempty" jsonschema:"Relative source directory."`

	Limits *protocol.Limits `json:"limits,omitempty" yaml:"limits,omitempty" jsonschema:"How often the app may be called: rates such as 600/min for all callers together (total), each signed-in identity (identity) and each calling app (caller). Server limits count every request, and a tool's limits count its calls as well."`
}

func CanonicalOrigin(raw string) (string, error) {
	origin := strings.TrimSuffix(raw, "/")
	if !strings.Contains(origin, "://") {
		origin = protocol.HTTPSPrefix + origin
	}
	canonical, err := protocol.CanonicalOrigin(origin)
	if err != nil {
		return "", fmt.Errorf("origin %q is invalid: expected HOST[:PORT] or https://HOST[:PORT]", raw)
	}
	return canonical, nil
}

func Parse(data []byte, file string) (Spec, error) {
	sourceName := scaffold.Relative(file)
	var raw any
	var doc []byte
	var p Spec
	err := yaml.Unmarshal(data, &raw)
	if err == nil {
		doc, err = json.Marshal(raw)
	}
	if err == nil {
		err = protocol.DecodeJSONNonNull(doc, &p)
	}
	if err != nil {
		return Spec{}, fmt.Errorf("%s: %w", sourceName, err)
	}
	var errs []string
	if _, err := CanonicalOrigin(p.Origin); p.Origin != "" && err != nil {
		errs = append(errs, sourceName+": "+err.Error())
	}
	if len(p.Apps) == 0 {
		errs = append(errs, sourceName+": apps must contain at least one entry")
	}
	names := map[string]bool{}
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
			{a.Name != "" && names[a.Name], fmt.Sprintf(".name duplicates '%s'", a.Name)},
		} {
			if check.bad {
				errs = append(errs, label+check.msg)
			}
		}
		names[a.Name] = true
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
		return Spec{}, errors.New(strings.Join(errs, "\n"))
	}
	return p, nil
}
