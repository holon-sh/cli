package scaffold

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"
	"golang.org/x/sync/errgroup"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/typegen"
)

//go:embed all:templates
var templates embed.FS

type Versions struct{ SDK, UI, CLI string }

type Project struct {
	Dir, Language, Name string
	Versions            Versions
}

const (
	build      = "vite build"
	cliPackage = "holon-types"
)

var (
	Languages = []string{typegen.TargetGo, typegen.TargetPy, typegen.TargetTS}
	shared    = []string{"package.json", ".gitignore", "tsconfig.json", "pyproject.toml", "go.mod", ".python-version"}
	client    = &http.Client{Timeout: 30 * time.Second}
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
		data, err := os.ReadFile(manifest)
		if err == nil {
			err = json.Unmarshal(data, &pkg)
		}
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

func (p Project) Write() (created, changed, notes []string, err error) {
	existing := typegen.IsFile(filepath.Join(p.Dir, typegen.Manifests[p.Language]))
	files, err := p.templates()
	if err != nil {
		return nil, nil, nil, err
	}
	fill := strings.NewReplacer("{{.App}}", AppName(p.Dir), "{{.Name}}", p.Name, "{{.Key}}", typegen.ServerKey(p.Name))
	for _, name := range slices.Sorted(maps.Keys(files)) {
		source, err := templates.ReadFile(files[name])
		if err != nil {
			return created, changed, notes, err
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
			if data, note, err = p.addPackages(data); err != nil {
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

func (p Project) templates() (map[string]string, error) {
	files := map[string]string{}
	for _, root := range []string{"templates/" + p.Language, "templates/ui"} {
		err := fs.WalkDir(templates, root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			relative := strings.TrimSuffix(strings.TrimPrefix(name, root+"/"), ".tmpl")
			if base := path.Base(relative); strings.HasPrefix(base, "_") {
				relative = path.Join(path.Dir(relative), "."+base[1:])
			}
			if _, ok := files[relative]; !ok {
				files[relative] = name
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

func (p Project) addPackages(data []byte) ([]byte, string, error) {
	var pkg typegen.PackageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, "", err
	}
	dependencies := map[string]string{"@modelcontextprotocol/ext-apps": "^2.0.4", typegen.NodePackages[typegen.TargetUI]: p.Versions.UI}
	dev := map[string]string{"@types/node": "^26.6.6", "typescript": "^7.0.2", "vite": "^8.3.7"}
	if p.Language == typegen.TargetTS {
		dependencies["@modelcontextprotocol/server"], dependencies[typegen.NodePackages[typegen.TargetTS]], dependencies["zod"] = "^2.4.0", p.Versions.SDK, "^4.6.7"
		dev[cliPackage] = p.Versions.CLI
	}
	for _, section := range []struct {
		name     string
		packages map[string]string
	}{{"dependencies", dependencies}, {"devDependencies", dev}} {
		for _, name := range slices.Sorted(maps.Keys(section.packages)) {
			if pkg.Declares(name) {
				continue
			}
			updated, err := typegen.AddPackageMember(data, section.name, name, section.packages[name])
			if err != nil {
				return nil, "", err
			}
			if updated != nil {
				data = updated
			}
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

func (p Project) PythonRequirements() ([]string, []string) {
	return []string{typegen.PythonRuntime + "==" + p.Versions.SDK, "mcp>=2.3,<3"}, []string{cliPackage + "==" + p.Versions.CLI}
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

func Resolve(ctx context.Context, language, cliVersion string) (Versions, error) {
	var v Versions
	if semver.IsValid("v"+cliVersion) && semver.Build("v"+cliVersion) == "" {
		v.CLI = cliVersion
	}
	npmBase := strings.TrimSuffix(cmp.Or(os.Getenv("npm_config_registry"), os.Getenv("NPM_CONFIG_REGISTRY"), "https://registry.npmjs.org"), "/")
	group, ctx := errgroup.WithContext(ctx)
	lookup := func(version *string, name, location string) {
		if *version != "" {
			return
		}
		group.Go(func() error {
			data, err := clientutil.Get(ctx, client, location, 16<<20)
			var doc struct {
				Version string
				Info    struct{ Version string }
			}
			if err == nil {
				err = json.Unmarshal(data, &doc)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if *version = cmp.Or(doc.Version, doc.Info.Version); *version == "" {
				return fmt.Errorf("%s: no release", name)
			}
			return nil
		})
	}
	npm := func(pin *string, pkg string) { lookup(pin, "npm "+pkg, npmBase+"/"+url.PathEscape(pkg)+"/latest") }
	pypi := func(pin *string, pkg string) {
		lookup(pin, "PyPI "+pkg, "https://pypi.org/pypi/"+url.PathEscape(pkg)+"/json")
	}
	npm(&v.UI, typegen.NodePackages[typegen.TargetUI])
	switch language {
	case typegen.TargetTS:
		npm(&v.SDK, typegen.NodePackages[typegen.TargetTS])
		npm(&v.CLI, cliPackage)
	case typegen.TargetPy:
		pypi(&v.SDK, typegen.PythonRuntime)
		pypi(&v.CLI, cliPackage)
	}
	err := group.Wait()
	return v, err
}
