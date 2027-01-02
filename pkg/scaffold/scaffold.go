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

	"github.com/holon-sh/cli/pkg/typegen"
)

//go:embed all:templates
var templates embed.FS

type Project struct {
	Dir, Language, Name string
}

const (
	build   = "vite build"
	pageSDK = "@holon-sh/ui"
)

var (
	Languages = []string{typegen.TargetGo, typegen.TargetPy, typegen.TargetTS}
	shared    = []string{"package.json", ".gitignore", "tsconfig.json", "pyproject.toml", "go.mod", ".python-version"}
)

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
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	if !slices.ContainsFunc(entries, func(entry fs.DirEntry) bool {
		return entry.IsDir() || entry.Name() != "holon.yaml" && entry.Name() != "holon.yml"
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
		pkg, err := typegen.ReadPackageJSON(p.Dir)
		if err != nil {
			return err
		}
		if pkg.Launches() {
			return fmt.Errorf("%s's package.json has main or a start script, which Holon would run instead of app.ts; create the app in its own directory instead, such as holon init %s", base, beside)
		}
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
	for name := range p.templates() {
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
	ui, err := p.pagePackage()
	if err != nil {
		return nil, nil, nil, err
	}
	existing := typegen.IsFile(filepath.Join(p.Dir, typegen.Manifests[p.Language]))
	files := p.templates()
	fill := strings.NewReplacer(
		"{{.App}}", AppName(p.Dir),
		"{{.Name}}", p.Name,
		"{{.UI}}", ui,
	)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		var source []byte
		for _, tmpl := range files[name] {
			part, _ := templates.ReadFile(tmpl)
			source = appendLines(source, part)
		}
		data, target := []byte(fill.Replace(string(source))), filepath.Join(p.Dir, filepath.FromSlash(name))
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
		case name == "package.json":
			if present {
				data = current
			}
			var note string
			if data, note, err = p.addPackages(data, ui); err != nil {
				return created, changed, notes, fmt.Errorf("%s: %w", target, err)
			}
			if note != "" {
				notes = append(notes, note)
			}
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
			files[relative] = append(files[relative], name)
			return nil
		})
		if err != nil {
			panic(err)
		}
	}
	return files
}

func (p Project) pagePackage() (string, error) {
	former := typegen.NodePackages[typegen.TargetUI]
	pkg, err := typegen.ReadPackageJSON(p.Dir)
	if err != nil || pkg.Declares(former) {
		return former, err
	}
	if pkg.Declares(pageSDK) {
		targets, err := typegen.DeclaredTargets(p.Dir)
		if err != nil || !slices.Contains(targets, typegen.TargetUI) {
			return former, err
		}
	}
	return pageSDK, nil
}

func (p Project) addPackages(data []byte, ui string) ([]byte, string, error) {
	var pkg typegen.PackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, "", err
	}
	dependencies := map[string]string{"@modelcontextprotocol/ext-apps": "^2.2.0", ui: "latest"}
	dev := map[string]string{"@types/node": "^26.6.12", "typescript": "^7.1.2", "vite": "^8.4.6"}
	if p.Language == typegen.TargetTS {
		dependencies["@modelcontextprotocol/server"], dependencies[typegen.NodePackages[typegen.TargetTS]] = "^2.6.0", "latest"
		dev["holon-types"] = "latest"
	}
	add := func(section, name, value string) error {
		updated, err := typegen.AddPackageMember(data, section, name, value)
		if updated != nil {
			data = updated
		}
		return err
	}
	for _, section := range []struct {
		name     string
		packages map[string]string
	}{{"dependencies", dependencies}, {"devDependencies", dev}} {
		for _, name := range slices.Sorted(maps.Keys(section.packages)) {
			if !pkg.Declares(name) {
				if err := add(section.name, name, section.packages[name]); err != nil {
					return nil, "", err
				}
			}
		}
	}
	switch current, ok := pkg.Scripts["build"]; {
	case !ok:
		err := add("scripts", "build", build)
		return data, "", err
	case current == build:
		return data, "", nil
	default:
		return data, "kept package.json's build script: Holon builds the view with it, so it must also run " + build, nil
	}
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
