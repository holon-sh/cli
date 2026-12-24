package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/scaffold"
	"github.com/holon-sh/cli/pkg/typegen"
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

// ErrNoApps says what makes a folder an app.
var ErrNoApps = errors.New("no apps found: declare them in holon.yaml, or give this folder or one in it a server.py, server.ts or server.js and a pyproject.toml or package.json that depends on an MCP server SDK")

// DiscoverApps finds the app in dir or, when dir is not an app, those in the folders in it. An app is a folder with a
// server.json, or with a server.py, server.ts or server.js and a pyproject.toml or package.json that depends on an MCP
// server SDK.
func DiscoverApps(dir string) ([]App, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	var declared struct{ Name string }
	switch data, err := clientutil.ReadRegularFile(filepath.Join(absDir, "server.json"), "server descriptor", mcpregistry.MaxDescriptorBytes); {
	case err == nil:
		if err := json.Unmarshal(data, &declared); err != nil {
			return nil, fmt.Errorf("%s: decode server.json: %w", scaffold.Relative(absDir), err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	default:
		apps, err := discoverChildren(absDir)
		if err != nil || !runsFromSource(absDir) || len(apps) > 0 && !typegen.MakesServer(absDir) {
			return apps, err
		}
		declared.Name = typegen.ProjectName(absDir)
	}
	for _, name := range []string{path.Base(declared.Name), scaffold.AppName(absDir)} {
		if protocol.ValidAppName(name) {
			return []App{{Name: name, Path: absDir}}, nil
		}
	}
	return nil, fmt.Errorf("%s: cannot derive a valid app name from %q or the directory's name", scaffold.Relative(absDir), declared.Name)
}

func discoverChildren(dir string) ([]App, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var apps []App
	for _, entry := range entries {
		name, sub := entry.Name(), filepath.Join(dir, entry.Name())
		if entry.IsDir() && protocol.ValidAppName(name) && (hasFile(sub, "server.json") || runsFromSource(sub)) {
			apps = append(apps, App{Name: name, Path: sub})
		}
	}
	if len(apps) == 1 && apps[0].Name == "server" && hasFile(dir, projects...) && !hasFile(apps[0].Path, projects...) {
		return nil, nil
	}
	return apps, nil
}

var (
	projects  = []string{"package.json", "pyproject.toml", "go.mod"}
	nodeSDK   = regexp.MustCompile(`"@modelcontextprotocol/server"\s*:`)
	pythonSDK = regexp.MustCompile(`(?i)["'](holon[-_.]sh|mcp)["'\[<>=~!;@ ]`)
)

func runsFromSource(dir string) bool {
	file, sdk := "package.json", nodeSDK
	entry, err := typegen.SourceEntry(dir)
	switch path.Ext(entry) {
	case ".py":
		file, sdk = "pyproject.toml", pythonSDK
	case "", ".go":
		return false
	}
	data, _ := os.ReadFile(filepath.Join(dir, file))
	return err == nil && sdk.Match(data)
}

func hasFile(dir string, names ...string) bool {
	return slices.ContainsFunc(names, func(name string) bool {
		info, err := os.Lstat(filepath.Join(dir, name))
		return err == nil && info.Mode().IsRegular()
	})
}
