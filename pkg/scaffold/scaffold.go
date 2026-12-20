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

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/typegen"
)

//go:embed all:templates
var templates embed.FS

// Languages are the languages an app can be written in, by their --lang names.
var Languages = []string{typegen.TargetGo, typegen.TargetPy, typegen.TargetTS}

const (
	cliPackage = "holon-types"
	build      = "vite build"
)

// Project is an app in Dir, whose MCP server is named Name.
type Project struct{ Dir, Language, Name string }

func AppName(dir string) string { return typegen.ServerKey(filepath.Base(dir)) }

var shared = []string{"package.json", ".gitignore", "tsconfig.json", "pyproject.toml", "go.mod", ".python-version"}

// Detect reports whether dir holds a project, and the languages an app there can be written in: any
// into an empty or absent directory, and otherwise the languages whose manifests dir has.
func Detect(dir string) (languages []string, existing bool, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(entries) == 0 {
		return Languages, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	for _, language := range Languages {
		if clientutil.IsFile(filepath.Join(dir, typegen.Manifests[language])) {
			languages = append(languages, language)
		}
	}
	return languages, true, nil
}

// Check reports why the app cannot be written: in an existing project, a file the app adds that is
// already there, another server entry, or a project Holon would not run the server of.
func (p Project) Check() error {
	_, existing, err := Detect(p.Dir)
	if err != nil || !existing {
		return err
	}
	base, beside := filepath.Base(p.Dir), clientutil.Relative(filepath.Join(p.Dir, "mcp"))
	if manifest := typegen.Manifests[p.Language]; !clientutil.IsFile(filepath.Join(p.Dir, manifest)) {
		return fmt.Errorf("%s has no %s: holon init adds a %s app beside one, or creates the app in an empty directory", base, manifest, p.Language)
	}
	switch p.Language {
	case typegen.TargetPy:
		for _, lock := range []string{"poetry.lock", "pdm.lock"} {
			if clientutil.IsFile(filepath.Join(p.Dir, lock)) {
				return fmt.Errorf("%s has %s: holon init adds Python dependencies with uv, so create the app in its own directory instead, such as holon init %s", base, lock, beside)
			}
		}
	case typegen.TargetTS:
		pkg, _, err := typegen.ReadPackageJSON(p.Dir)
		if err != nil {
			return err
		}
		if pkg.Launches() {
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

// Write writes the app after Check accepts it, and returns the files it created and those it
// changed. An existing project keeps its manifest, tsconfig.json and scripts, gains the build script
// when absent and the app's lines in its .gitignore; notes say what the project may still need.
func (p Project) Write() (created, changed, notes []string, err error) {
	existing := clientutil.IsFile(filepath.Join(p.Dir, typegen.Manifests[p.Language]))
	files, err := p.templates()
	if err != nil {
		return nil, nil, nil, err
	}
	fill := strings.NewReplacer("{{.App}}", AppName(p.Dir), "{{.Name}}", p.Name, "{{.Key}}", typegen.ServerKey(p.Name))
	for _, name := range slices.Sorted(maps.Keys(files)) {
		var data []byte
		for _, src := range files[name] {
			source, err := templates.ReadFile(src)
			if err != nil {
				return created, changed, notes, err
			}
			data = appendLines(data, []byte(fill.Replace(string(source))))
		}
		target := filepath.Join(p.Dir, filepath.FromSlash(name))
		current, err := os.ReadFile(target)
		present := err == nil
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
		case name == "package.json" && present:
			var note string
			if data, note, err = ensureBuildScript(current); err != nil {
				return created, changed, notes, fmt.Errorf("%s: %w", target, err)
			}
			if note != "" {
				notes = append(notes, note)
			}
		}
		if !present {
			if err := create(target, data); err != nil {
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
		err := fs.WalkDir(templates, root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			relative := strings.TrimSuffix(strings.TrimPrefix(name, root+"/"), ".tmpl")
			if base := path.Base(relative); strings.HasPrefix(base, "_") {
				relative = path.Join(path.Dir(relative), "."+base[1:])
			}
			if len(files[relative]) == 0 || relative == ".gitignore" {
				files[relative] = append(files[relative], name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

func ensureBuildScript(data []byte) ([]byte, string, error) {
	var pkg typegen.PackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, "", err
	}
	if current, ok := pkg.Scripts["build"]; !ok {
		updated, err := typegen.AddPackageMember(data, "scripts", "build", build)
		return updated, "", err
	} else if current != build {
		return data, "kept package.json's build script: Holon builds the view with it, so it must also run " + build, nil
	}
	return data, "", nil
}

func exactVersion(cliVersion string) string {
	if semver.IsValid("v"+cliVersion) && semver.Build("v"+cliVersion) == "" {
		return cliVersion
	}
	return ""
}

// NPMPackages returns the runtime and development npm packages the app needs that package.json does not already declare.
func (p Project) NPMPackages(cliVersion string) (dependencies, dev []string, err error) {
	pkg, _, err := typegen.ReadPackageJSON(p.Dir)
	if err != nil {
		return nil, nil, err
	}
	want := func(specs map[string]string) (missing []string) {
		for _, name := range slices.Sorted(maps.Keys(specs)) {
			if !pkg.Declares(name) {
				missing = append(missing, name+"@"+specs[name])
			}
		}
		return missing
	}
	deps := map[string]string{"@modelcontextprotocol/ext-apps": "^2.0.4", typegen.NodePackages[typegen.TargetUI]: "latest"}
	devDeps := map[string]string{"@types/node": "^26.6.6", "typescript": "^7.0.2", "vite": "^8.3.7"}
	if p.Language == typegen.TargetTS {
		deps["@modelcontextprotocol/server"], deps[typegen.NodePackages[typegen.TargetTS]], deps["zod"] = "^2.4.0", "latest", "^4.6.7"
		devDeps[cliPackage] = cmp.Or(exactVersion(cliVersion), "latest")
	}
	return want(deps), want(devDeps), nil
}

// PythonRequirements are the Python requirements the app needs: dependencies, which a project
// declares directly, and development ones, which it only needs installed.
func (p Project) PythonRequirements(cliVersion string) (dependencies, dev []string) {
	cli := cliPackage
	if v := exactVersion(cliVersion); v != "" {
		cli += "==" + v
	}
	return []string{typegen.PythonRuntime, "mcp>=2.3,<3"}, []string{cli}
}

func appendLines(current, more []byte) []byte {
	if len(current) == 0 {
		return more
	}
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

func create(target string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return errors.Join(err, file.Close())
}
