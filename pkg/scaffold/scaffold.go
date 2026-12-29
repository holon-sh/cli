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
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"github.com/holon-sh/cli/pkg/typegen"
)

//go:embed all:templates
var templates embed.FS

type Project struct {
	Dir, Language, Name string
	NoPage              bool
}

const build = "vite build"

var Languages = []string{typegen.TargetGo, typegen.TargetPy, typegen.TargetTS}

func AppName(dir string) string { return typegen.ServerKey(filepath.Base(dir)) }

func (p Project) NeedsNode() bool { return !p.NoPage || p.Language == typegen.TargetTS }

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
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	if !slices.ContainsFunc(entries, func(entry fs.DirEntry) bool {
		return entry.IsDir() || !slices.Contains([]string{"holon.yaml", "holon.yml"}, entry.Name())
	}) {
		return Languages, false, nil
	}
	for _, language := range Languages {
		if typegen.IsFile(filepath.Join(dir, typegen.Manifests[language])) {
			languages = append(languages, language)
		}
	}
	return languages, true, nil
}

func (p Project) Check() error {
	languages, existing, err := Detect(p.Dir)
	if err != nil || !existing {
		return err
	}
	base, beside := filepath.Base(p.Dir), Relative(filepath.Join(p.Dir, "mcp"))
	if !slices.Contains(languages, p.Language) {
		return fmt.Errorf("%s has no %s: holon init adds a %s app beside one, or creates the app in an empty directory", base, typegen.Manifests[p.Language], p.Language)
	}
	switch p.Language {
	case typegen.TargetPy:
		for _, lock := range []string{"poetry.lock", "pdm.lock"} {
			if typegen.IsFile(filepath.Join(p.Dir, lock)) {
				return fmt.Errorf("%s has %s: holon init adds Python dependencies with uv, so create the app in its own directory instead, such as holon init %s", base, lock, beside)
			}
		}
	case typegen.TargetTS:
		if pkg, err := typegen.ReadPackageJSON(p.Dir); err != nil {
			return err
		} else if pkg.Launches() {
			return fmt.Errorf("%s's package.json has main or a start script, which Holon would run instead of server.ts; create the app in its own directory instead, such as holon init %s", base, beside)
		}
	}
	var conflicts []string
	if entry, err := typegen.SourceEntry(p.Dir); err != nil || entry != "" {
		conflicts = append(conflicts, cmp.Or(entry, "server entries"))
	}
	patterns := map[string][]string{typegen.TargetGo: {"*.go"}, typegen.TargetPy: {"server.py"}, typegen.TargetTS: {"server.ts"}}[p.Language]
	if !p.NoPage {
		patterns = append(patterns, "vite.config.*", "ui")
	}
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(filepath.Join(p.Dir, pattern))
		for _, match := range matches {
			conflicts = append(conflicts, filepath.Base(match))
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
	files := p.templates()
	values := struct {
		App, Name string
		Page      bool
	}{AppName(p.Dir), p.Name, !p.NoPage}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		var source []byte
		for _, tmpl := range files[name] {
			part, _ := templates.ReadFile(tmpl)
			source = appendLines(source, part)
		}
		var rendered bytes.Buffer
		if err := template.Must(template.New(name).Parse(string(source))).Execute(&rendered, values); err != nil {
			return created, changed, notes, err
		}
		data, target := rendered.Bytes(), filepath.Join(p.Dir, filepath.FromSlash(name))
		current, err := os.ReadFile(target)
		present := err == nil
		switch {
		case name == ".python-version" && existing:
			continue
		case present && slices.Contains([]string{"tsconfig.json", "pyproject.toml", "go.mod"}, name):
			if name == "tsconfig.json" && !p.NoPage {
				notes = append(notes, "kept tsconfig.json: holon types check uses it, so it must include ui/ with the DOM library and the node types")
			}
			continue
		case name == ".gitignore" && present:
			data = appendLines(current, data)
		case name == "package.json":
			if present {
				data = current
			}
			var added []string
			if data, added, err = p.addPackages(data); err != nil {
				return created, changed, notes, fmt.Errorf("%s: %w", target, err)
			}
			notes = append(notes, added...)
		}
		switch {
		case !present:
			if err := create(target, data); err != nil {
				return created, changed, notes, err
			}
			created = append(created, name)
		case !bytes.Equal(current, data):
			if err := os.WriteFile(target, data, 0o644); err != nil {
				return created, changed, notes, err
			}
			changed = append(changed, name)
		}
	}
	return created, changed, notes, nil
}

func (p Project) templates() map[string][]string {
	roots := []string{"templates/" + p.Language}
	if p.NeedsNode() {
		roots = append(roots, "templates/node")
	}
	if !p.NoPage {
		roots = append(roots, "templates/ui")
	}
	files := map[string][]string{}
	for _, root := range roots {
		_ = fs.WalkDir(templates, root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				panic(err)
			}
			if entry.IsDir() {
				return nil
			}
			relative := strings.TrimSuffix(strings.TrimPrefix(name, root+"/"), ".tmpl")
			if base, ok := strings.CutPrefix(relative, "_"); ok {
				relative = "." + base
			}
			files[relative] = append(files[relative], name)
			return nil
		})
	}
	return files
}

func (p Project) addPackages(data []byte) ([]byte, []string, error) {
	var pkg typegen.PackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, nil, err
	}
	var err error
	add := func(section, name, value string) {
		if err == nil {
			var updated []byte
			if updated, err = typegen.AddPackageMember(data, section, name, value); updated != nil {
				data = updated
			}
		}
	}
	addDep := func(section, name, value string) {
		if !pkg.Declares(name) {
			add(section, name, value)
		}
	}
	var notes []string
	if !p.NoPage {
		addDep("dependencies", "@modelcontextprotocol/ext-apps", "^2.2.0")
		addDep("dependencies", typegen.NodePackages[typegen.TargetUI], "latest")
		addDep("devDependencies", "vite", "^8.4.6")
		switch current, ok := pkg.Scripts["build"]; {
		case !ok:
			add("scripts", "build", build)
		case current != build:
			notes = []string{"kept package.json's build script: Holon builds the view with it, so it must also run " + build}
		}
	}
	if p.Language == typegen.TargetTS {
		addDep("dependencies", "@modelcontextprotocol/server", "^2.6.0")
		addDep("dependencies", typegen.NodePackages[typegen.TargetTS], "latest")
		addDep("devDependencies", "holon-types", "latest")
	}
	addDep("devDependencies", "@types/node", "^26.6.12")
	addDep("devDependencies", "typescript", "^7.1.2")
	return data, notes, err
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

func create(target string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	return cmp.Or(err, file.Close())
}
