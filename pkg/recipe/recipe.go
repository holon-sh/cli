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

var pythonMarkers = []string{"pyproject.toml", "requirements.txt", "poetry.lock", "pdm.lock", "uv.lock"}
var otherNodeLocks = []string{"bun.lock", "bun.lockb", ".bun-version", "yarn.lock"}

// Read returns the recipe of the npm, pnpm or uv project in source.
func Read(source fs.FS) (Recipe, error) {
	var files []string
	err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && recipeFile(name) {
			files = append(files, name)
		}
		return err
	})
	if err != nil {
		return Recipe{}, err
	}
	if python := keep(pythonMarkers, func(name string) bool { return slices.Contains(files, name) }); len(python) > 0 {
		if !slices.Contains(files, "uv.lock") {
			return Recipe{}, fmt.Errorf("found %s but no uv.lock: Python projects install with uv from a pyproject.toml and its uv.lock", strings.Join(python, ", "))
		}
		page, err := node(source, files)
		recipe := Recipe{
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
			recipe.Deploy.Build = slices.Concat(page.Build, [][]string{{"rm", "-rf", "node_modules"}})
		}
		return recipe, err
	}
	if !slices.Contains(files, "package.json") {
		return Recipe{}, errors.New("found neither package.json nor pyproject.toml")
	}
	return node(source, files)
}

type packageJSON struct {
	PackageManager string            `json:"packageManager"`
	Engines        map[string]string `json:"engines"`
	Scripts        map[string]string `json:"scripts"`
	DevEngines     struct {
		PackageManager declarations `json:"packageManager"`
	} `json:"devEngines"`
}

type declarations []string

func (d *declarations) UnmarshalJSON(data []byte) error {
	type declaration struct {
		Name string `json:"name"`
	}
	var many []declaration
	if err := json.Unmarshal(data, &many); err != nil {
		var one declaration
		if err := json.Unmarshal(data, &one); err != nil {
			return err
		}
		many = []declaration{one}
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
	if other := keep(otherNodeLocks, func(name string) bool { return slices.Contains(files, name) }); len(other) > 0 {
		return Recipe{}, fmt.Errorf("found %s: Node.js projects install with npm or pnpm", other[0])
	}
	data, err := fs.ReadFile(source, "package.json")
	if err != nil {
		return Recipe{}, err
	}
	var manifest packageJSON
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
	recipe := Recipe{
		Inputs: keep(files, nodeInput), Install: [][]string{{manager, "install"}}, Serve: []string{"node_modules/.bin/holon-serve"},
		Deploy: Deploy{Install: [][]string{{manager, "install"}}, Freeze: runtimecontract.Freeze{Dependencies: []string{"node_modules"}}},
	}
	if manifest.Scripts["build"] != "" {
		recipe.Build = [][]string{{manager, "run", "build"}}
	}
	recipe.Deploy.Build = recipe.Build
	if manager == "pnpm" {
		recipe.Deploy.Build = slices.Concat(recipe.Build, [][]string{{"rm", "-f", "node_modules/.modules.yaml", "node_modules/.pnpm-workspace-state-v1.json"}})
		if slices.Contains(files, "pnpm-lock.yaml") {
			recipe.Deploy.Install = [][]string{{"pnpm", "install", "--frozen-lockfile"}}
		}
	}
	return recipe, nil
}

func keep(names []string, wanted func(name string) bool) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !wanted(name) })
}

func recipeFile(name string) bool {
	return nodeInput(name) || pythonInput(name) || slices.Contains(pythonMarkers, name) || slices.Contains(otherNodeLocks, name)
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
