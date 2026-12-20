// Package recipe decides how a development environment installs, builds and starts an app from its source.
package recipe

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/holon-sh/protocol/runtimecontract"
)

// Recipe is how a development environment runs a project: Install whenever a file in Inputs changes, then Build, then
// Serve followed by the project's server entry.
type Recipe struct {
	Inputs  []string
	Install [][]string
	Build   [][]string
	Serve   []string
	Deploy  Deploy
}

type Deploy struct {
	Install [][]string
	Build   [][]string
	Freeze  runtimecontract.Freeze
}

// Read returns the recipe of the npm, pnpm or uv project in source.
func Read(source fs.FS) (Recipe, error) {
	var files []string
	err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, name)
		}
		return err
	})
	if err != nil {
		return Recipe{}, err
	}
	if python := keep([]string{"pyproject.toml", "requirements.txt", "poetry.lock", "pdm.lock", "uv.lock"}, func(n string) bool { return slices.Contains(files, n) }); len(python) > 0 {
		if !slices.Contains(files, "uv.lock") {
			return Recipe{}, fmt.Errorf("found %s but no uv.lock: Python projects install with uv from a pyproject.toml and its uv.lock", strings.Join(python, ", "))
		}
		page, err := node(source, files)
		r := Recipe{
			Inputs:  append(keep(files, pythonInput), page.Inputs...),
			Install: append([][]string{{"uv", "sync"}}, page.Install...),
			Build:   page.Build,
			Serve:   []string{".venv/bin/python", "-m", "holon.serve"},
			Deploy: Deploy{
				Install: append([][]string{{"uv", "sync", "--locked", "--no-dev"}}, page.Deploy.Install...),
				Freeze:  runtimecontract.Freeze{Dependencies: []string{".venv"}},
			},
		}
		if page.Install != nil {
			r.Deploy.Build = slices.Concat(page.Build, [][]string{{"rm", "-rf", "node_modules"}})
		}
		return r, err
	}
	if !slices.Contains(files, "package.json") {
		return Recipe{}, errors.New("found neither package.json nor pyproject.toml")
	}
	return node(source, files)
}

type declarations []string

func (d *declarations) UnmarshalJSON(data []byte) error {
	var many []struct{ Name string }
	if err := json.Unmarshal(data, &many); err != nil {
		var one struct{ Name string }
		if err := json.Unmarshal(data, &one); err != nil {
			return err
		}
		many = append(many, one)
	}
	for _, declared := range many {
		*d = append(*d, declared.Name)
	}
	return nil
}

func node(source fs.FS, files []string) (Recipe, error) {
	if !slices.Contains(files, "package.json") {
		return Recipe{}, nil
	}
	for _, other := range []string{"bun.lock", "bun.lockb", ".bun-version", "yarn.lock"} {
		if slices.Contains(files, other) {
			return Recipe{}, fmt.Errorf("found %s: Node.js projects install with npm or pnpm", other)
		}
	}
	data, err := fs.ReadFile(source, "package.json")
	if err != nil {
		return Recipe{}, err
	}
	var manifest struct {
		PackageManager  string
		Engines, Scripts map[string]string
		DevEngines      struct{ PackageManager declarations }
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return Recipe{}, fmt.Errorf("package.json: %w", err)
	}
	declared := manifest.DevEngines.PackageManager
	if manifest.PackageManager != "" {
		name, _, _ := strings.Cut(manifest.PackageManager, "@")
		declared = append(declared, name)
	}
	for _, name := range []string{"npm", "pnpm", "yarn", "bun"} {
		if _, ok := manifest.Engines[name]; ok {
			declared = append(declared, name)
		}
	}
	slices.Sort(declared)
	if declared = slices.Compact(declared); len(declared) > 1 {
		return Recipe{}, fmt.Errorf("package.json declares the package managers %s", strings.Join(declared, " and "))
	}
	manager := "npm"
	if slices.Contains(files, "pnpm-lock.yaml") || slices.Contains(files, "pnpm-workspace.yaml") {
		manager = "pnpm"
	}
	if len(declared) == 1 {
		manager = declared[0]
	}
	if manager != "npm" && manager != "pnpm" {
		return Recipe{}, fmt.Errorf("package.json declares the package manager %s: Node.js projects install with npm or pnpm", manager)
	}
	r := Recipe{
		Inputs: keep(files, nodeInput), Install: [][]string{{manager, "install"}}, Serve: []string{"node_modules/.bin/holon-serve"},
		Deploy: Deploy{Install: [][]string{{manager, "install"}}, Freeze: runtimecontract.Freeze{Dependencies: []string{"node_modules"}}},
	}
	if manifest.Scripts["build"] != "" {
		r.Build = [][]string{{manager, "run", "build"}}
	}
	r.Deploy.Build = r.Build
	if manager == "pnpm" {
		r.Deploy.Build = slices.Concat(r.Build, [][]string{{"rm", "-f", "node_modules/.modules.yaml", "node_modules/.pnpm-workspace-state-v1.json"}})
		if slices.Contains(files, "pnpm-lock.yaml") {
			r.Deploy.Install = [][]string{{"pnpm", "install", "--frozen-lockfile"}}
		}
	}
	return r, nil
}

func keep(names []string, wanted func(string) bool) (kept []string) {
	for _, name := range names {
		if wanted(name) {
			kept = append(kept, name)
		}
	}
	return kept
}

func pythonInput(name string) bool {
	return path.Base(name) == "pyproject.toml" || slices.Contains([]string{"uv.lock", "uv.toml", ".python-version"}, name)
}

func nodeInput(name string) bool {
	return slices.Contains([]string{".nvmrc", ".node-version"}, name) ||
		strings.HasPrefix(name, "patches/") || slices.Contains([]string{
		"package.json", "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "pnpm-workspace.yaml",
		"binding.gyp", ".npmrc", ".pnpmfile.cjs", "pnpmfile.cjs",
	}, path.Base(name))
}
