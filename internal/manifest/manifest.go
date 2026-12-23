package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/mcpregistry"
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
	if p.Origin == "" && len(p.Apps) == 0 {
		errs = append(errs, sourceName+": declare origin or at least one app")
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

func DiscoverApps(dir string) ([]App, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	rootDesc := filepath.Join(absDir, "server.json")
	if info, err := os.Lstat(rootDesc); err == nil && !info.IsDir() {
		data, err := clientutil.ReadRegularFile(rootDesc, "server descriptor", mcpregistry.MaxDescriptorBytes)
		if err != nil {
			return nil, err
		}
		var raw struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("%s: decode server.json: %w", scaffold.Relative(rootDesc), err)
		}
		appName := appNameFromDescriptor(raw.Name, absDir)
		if !protocol.ValidAppName(appName) {
			return nil, fmt.Errorf("%s: cannot derive a valid app name from %q or directory %q", scaffold.Relative(rootDesc), raw.Name, filepath.Base(absDir))
		}
		return []App{{Name: appName, Path: absDir}}, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, err
	}
	var apps []App
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "node_modules" || !entry.IsDir() || !protocol.ValidAppName(name) {
			continue
		}
		sub := filepath.Join(absDir, name)
		info, err := os.Lstat(filepath.Join(sub, "server.json"))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		apps = append(apps, App{Name: name, Path: sub})
	}
	if len(apps) == 1 && apps[0].Name == "server" && hasProjectManifest(absDir) && !hasProjectManifest(apps[0].Path) {
		return nil, nil
	}
	return apps, nil
}

func appNameFromDescriptor(descName, dir string) string {
	if _, tail, hasSlash := strings.Cut(descName, "/"); hasSlash {
		if protocol.ValidAppName(tail) {
			return tail
		}
	} else if protocol.ValidAppName(descName) {
		return descName
	}
	return scaffold.AppName(dir)
}

func hasProjectManifest(dir string) bool {
	for _, name := range []string{"package.json", "pyproject.toml", "go.mod"} {
		if info, err := os.Lstat(filepath.Join(dir, name)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}
