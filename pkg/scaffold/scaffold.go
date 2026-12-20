// Package scaffold writes Holon apps: an MCP server and the view it serves, in Go, Python or
// TypeScript, into a new directory or beside an existing project in that language.
package scaffold

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/holon-sh/cli/pkg/typegen"
)

//go:embed all:templates
var templates embed.FS

const (
	build      = "vite build"
	cliPackage = "holon-types"
)

var (
	Languages = []string{typegen.TargetGo, typegen.TargetPy, typegen.TargetTS}
	shared    = []string{"package.json", ".gitignore", "tsconfig.json", "pyproject.toml", "go.mod", ".python-version"}
)

type Project struct {
	Dir, Language, Name, CLIVersion string
}

func AppName(dir string) string { return typegen.ServerKey(filepath.Base(dir)) }

func Relative(p string) string {
	if working, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(working, p); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	return p
}

func Detect(dir string) (languages []string, existing bool, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(entries) == 0 {
		return Languages, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	for _, language := range Languages {
		if typegen.IsFile(filepath.Join(dir, typegen.Manifests[language])) {
			languages = append(languages, language)
		}
	}
	return languages, true, nil
}

func (p Project) Check() error {
	_, existing, err := Detect(p.Dir)
	if err != nil || !existing {
		return err
	}
	base, beside := filepath.Base(p.Dir), Relative(filepath.Join(p.Dir, "mcp"))
	manifest := filepath.Join(p.Dir, typegen.Manifests[p.Language])
	if !typegen.IsFile(manifest) {
		return fmt.Errorf("%s has no %s: holon init adds a %s app beside one, or creates the app in an empty directory", base, filepath.Base(manifest), p.Language)
	}
	switch p.Language {
	case typegen.TargetPy:
		for _, lock := range []string{"poetry.lock", "pdm.lock"} {
			if typegen.IsFile(filepath.Join(p.Dir, lock)) {
				return fmt.Errorf("%s has %s: holon init adds Python dependencies with uv, so create the app in its own directory instead, such as holon init %s", base, lock, beside)
			}
		}
	case typegen.TargetTS:
		var pkg typegen.PackageJSON
		if data, err := os.ReadFile(manifest); err != nil {
			return err
		} else if err = json.Unmarshal(data, &pkg); err != nil {
			return err
		} else if pkg.Launches() {
			return fmt.Errorf("%s's package.json has main or a start script, which Holon would run instead of server.ts; create the app in its own directory instead, such as holon init %s", base, beside)
		}
	}
	files, err := p.templates()
	if err != nil {
		return err
	}
	var conflicts []string
	if entry, err := typegen.SourceEntry(p.Dir); err != nil || entry != "" {
		conflicts = append(conflicts, cmp.Or(entry, "server entries"))
	}
	patterns := []string{"vite.config.*"}
	if p.Language == typegen.TargetGo {
		patterns = append(patterns, "*.go")
	}
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(filepath.Join(p.Dir, pattern))
		for _, match := range matches {
			conflicts = append(conflicts, filepath.Base(match))
		}
	}
	for name := range files {
		if top, _, _ := strings.Cut(name, "/"); !slices.Contains(shared, name) {
			if _, err := os.Lstat(filepath.Join(p.Dir, top)); err == nil {
				conflicts = append(conflicts, top)
			}
		}
	}
	slices.Sort(conflicts)
	if conflicts = slices.Compact(conflicts); len(conflicts) > 0 {
		return fmt.Errorf("%s already has %s; create the app in its own directory instead, such as holon init %s", base, strings.Join(conflicts, ", "), beside)
	}
	return nil
}

func (p Project) Write() (created, changed, notes []string, err error) {
	existing := typegen.IsFile(filepath.Join(p.Dir, typegen.Manifests[p.Language]))
	files, err := p.templates()
	if err != nil {
		return nil, nil, nil, err
	}
	fill := strings.NewReplacer("{{.App}}", AppName(p.Dir), "{{.Name}}", p.Name, "{{.Key}}", typegen.ServerKey(p.Name))
	for _, name := range slices.Sorted(maps.Keys(files)) {
		var source []byte
		for _, tmpl := range files[name] {
			part, err := templates.ReadFile(tmpl)
			if err != nil {
				return created, changed, notes, err
			}
			source = appendLines(source, part)
		}
		data, target := []byte(fill.Replace(string(source))), filepath.Join(p.Dir, filepath.FromSlash(name))
		current, readErr := os.ReadFile(target)
		present := readErr == nil
		switch {
		case name == ".python-version" && existing:
			continue
		case present && slices.Contains([]string{"tsconfig.json", "pyproject.toml", "go.mod"}, name):
			if name == "tsconfig.json" {
				notes = append(notes, "kept tsconfig.json: holon types check uses it, so it must include ui/ with the DOM library and the node types")
			}
			continue
		case name == ".gitignore" && present:
			data = appendLines(current, data)
		case name == "package.json":
			if present {
				data = current
			}
			var note string
			if data, note, err = p.addPackages(data); err != nil {
				return created, changed, notes, fmt.Errorf("%s: %w", target, err)
			}
			if note != "" {
				notes = append(notes, note)
			}
		}
		if !present {
			if err := errors.Join(os.MkdirAll(filepath.Dir(target), 0o755), os.WriteFile(target, data, 0o644)); err != nil {
				return created, changed, notes, err
			}
			created = append(created, name)
		} else if !bytes.Equal(current, data) {
			if err := os.WriteFile(target, data, 0o644); err != nil {
				return created, changed, notes, err
			}
			changed = append(changed, name)
		}
	}
	return created, changed, notes, nil
}

func (p Project) templates() (map[string][]string, error) {
	files := map[string][]string{}
	for _, root := range []string{"templates/" + p.Language, "templates/ui"} {
		if err := fs.WalkDir(templates, root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			rel := strings.TrimSuffix(strings.TrimPrefix(name, root+"/"), ".tmpl")
			if base := path.Base(rel); strings.HasPrefix(base, "_") {
				rel = path.Join(path.Dir(rel), "."+base[1:])
			}
			if _, ok := files[rel]; !ok || rel == ".gitignore" {
				files[rel] = append(files[rel], name)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func (p Project) releaseCLI() string {
	if semver.IsValid("v"+p.CLIVersion) && semver.Build("v"+p.CLIVersion) == "" {
		return p.CLIVersion
	}
	return ""
}

func (p Project) addPackages(data []byte) ([]byte, string, error) {
	var pkg typegen.PackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, "", err
	}
	type dep struct{ section, name, version string }
	specs := []dep{
		{"dependencies", "@modelcontextprotocol/ext-apps", "^2.0.4"},
		{"dependencies", typegen.NodePackages[typegen.TargetUI], "latest"},
		{"devDependencies", "@types/node", "^26.6.6"},
		{"devDependencies", "typescript", "^7.0.2"},
		{"devDependencies", "vite", "^8.3.7"},
	}
	if p.Language == typegen.TargetTS {
		specs = append(specs,
			dep{"dependencies", "@modelcontextprotocol/server", "^2.4.0"},
			dep{"dependencies", typegen.NodePackages[typegen.TargetTS], "latest"},
			dep{"dependencies", "zod", "^4.6.7"},
			dep{"devDependencies", cliPackage, cmp.Or(p.releaseCLI(), "latest")},
		)
	}
	for _, s := range specs {
		if pkg.Declares(s.name) {
			continue
		}
		if updated, err := typegen.AddPackageMember(data, s.section, s.name, s.version); err != nil {
			return nil, "", err
		} else if updated != nil {
			data = updated
		}
	}
	switch current, ok := pkg.Scripts["build"]; {
	case !ok:
		updated, err := typegen.AddPackageMember(data, "scripts", "build", build)
		return updated, "", err
	case current == build:
		return data, "", nil
	default:
		return data, "kept package.json's build script: Holon builds the view with it, so it must also run " + build, nil
	}
}

func (p Project) PythonRequirements() (dependencies, dev []string) {
	cli := cliPackage
	if v := p.releaseCLI(); v != "" {
		cli += "==" + v
	}
	return []string{typegen.PythonRuntime, "mcp>=2.3,<3"}, []string{cli}
}

func appendLines(current, more []byte) []byte {
	key := func(line string) string { return strings.TrimSuffix(strings.TrimSpace(line), "/") }
	have := map[string]bool{}
	for line := range strings.Lines(string(current)) {
		have[key(line)] = true
	}
	out := current
	for line := range strings.Lines(string(more)) {
		if !have[key(line)] {
			if len(out) > 0 && out[len(out)-1] != '\n' {
				out = append(out, '\n')
			}
			out = append(out, line...)
		}
	}
	return out
}
