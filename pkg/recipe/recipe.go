package recipe

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	nodeModules = "node_modules"
	virtualEnv  = ".venv"
)

// DependencyDirs names the directories into which a project's dependencies install, for the platform that installs them.
var DependencyDirs = []string{nodeModules, virtualEnv}

type Recipe struct {
	Inputs    []string
	Install   [][]string
	Build     [][]string
	Compile   [][]string
	PreDeploy []string
	Start     []string
	Deploy    Deploy
}

type Deploy struct {
	Install [][]string
	Build   [][]string
	Freeze  runtimecontract.Freeze
}

// Read plans how to install, build and start the project in source. The language of entry, its server, picks the
// toolchain; without an entry, the project's manifests do.
func Read(source fs.FS, entry string) (Recipe, error) {
	var files []string
	if err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, name)
		}
		return err
	}); err != nil {
		return Recipe{}, err
	}
	hooks, err := hookartifact.Discover(source)
	if err != nil {
		return Recipe{}, err
	}
	hasNodeHook := slices.ContainsFunc(hooks, func(h protocol.Hook) bool { return h.Runtime == "node" })
	r, err := readProject(source, files, entry, hasNodeHook)
	if err != nil {
		return Recipe{}, err
	}
	if i := slices.IndexFunc(hooks, func(h protocol.Hook) bool { return h.Event == "pre-deploy" }); i >= 0 {
		r.PreDeploy = hookartifact.Command(hooks[i])
	}
	return r, nil
}

func readProject(source fs.FS, files []string, entry string, hasNodeHook bool) (Recipe, error) {
	python := keep([]string{"pyproject.toml", "requirements.txt", "poetry.lock", "pdm.lock", "uv.lock"}, func(n string) bool { return slices.Contains(files, n) })
	ext := path.Ext(entry)
	var r Recipe
	switch {
	case len(python) > 0 && (ext == ".py" || entry == ""):
		if !slices.Contains(files, "uv.lock") {
			return Recipe{}, fmt.Errorf("found %s but no uv.lock: Python projects install with uv from a pyproject.toml and its uv.lock", strings.Join(python, ", "))
		}
		r = Recipe{
			Inputs: keep(files, func(n string) bool {
				return path.Base(n) == "pyproject.toml" || slices.Contains([]string{"uv.lock", "uv.toml", ".python-version"}, n)
			}),
			Install: [][]string{{"uv", "sync"}}, Start: []string{".venv/bin/python", "-m", "holon.serve", entry},
			Deploy: Deploy{Install: [][]string{{"uv", "sync", "--locked", "--no-dev"}}, Freeze: runtimecontract.Freeze{Dependencies: []string{virtualEnv}}},
		}
	case slices.Contains(files, "go.mod") && (ext == ".go" || entry == ""):
		const server = ".holon/server"
		download, compile := [][]string{{"go", "mod", "download"}}, [][]string{{"go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w", "-o", server, "."}}
		r = Recipe{
			Inputs: keep(files, func(n string) bool {
				return slices.Contains([]string{"go.mod", "go.sum", "go.work", "go.work.sum"}, path.Base(n))
			}),
			Install: download, Compile: compile, Start: []string{server},
			Deploy: Deploy{Install: download, Build: compile, Freeze: runtimecontract.Freeze{Dependencies: []string{server}}},
		}
	case ext == ".py", ext == ".go", !slices.Contains(files, "package.json"):
		return Recipe{}, errors.New("found neither go.mod, package.json nor pyproject.toml")
	default:
		return node(source, files, entry)
	}
	if !slices.Contains(files, "package.json") {
		return r, nil
	}
	page, err := node(source, files, entry)
	r.Inputs, r.Install, r.Build = append(r.Inputs, page.Inputs...), slices.Concat(r.Install, page.Install), page.Build
	r.Deploy.Install = slices.Concat(r.Deploy.Install, page.Deploy.Install)
	if hasNodeHook {
		r.Deploy.Build = slices.Concat(page.Deploy.Build, r.Deploy.Build)
		r.Deploy.Freeze.Dependencies = append(r.Deploy.Freeze.Dependencies, page.Deploy.Freeze.Dependencies...)
	} else {
		r.Deploy.Build = slices.Concat(page.Build, [][]string{{"rm", "-rf", "node_modules"}}, r.Deploy.Build)
	}
	return r, err
}

func node(source fs.FS, files []string, entry string) (Recipe, error) {
	if other := keep([]string{"bun.lock", "bun.lockb", ".bun-version", "yarn.lock"}, func(n string) bool { return slices.Contains(files, n) }); len(other) > 0 {
		return Recipe{}, fmt.Errorf("found %s: Node.js projects install with npm or pnpm", other[0])
	}
	data, err := fs.ReadFile(source, "package.json")
	if err != nil {
		return Recipe{}, err
	}
	var manifest struct {
		PackageManager string            `json:"packageManager"`
		Engines        map[string]string `json:"engines"`
		Scripts        map[string]string `json:"scripts"`
		DevEngines     struct {
			PackageManager json.RawMessage `json:"packageManager"`
		} `json:"devEngines"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return Recipe{}, fmt.Errorf("package.json: %w", err)
	}
	var declared []string
	if raw := bytes.TrimSpace(manifest.DevEngines.PackageManager); len(raw) > 0 {
		if raw[0] == '{' {
			raw = slices.Concat([]byte("["), raw, []byte("]"))
		}
		var many []struct{ Name string }
		if err := json.Unmarshal(raw, &many); err != nil {
			return Recipe{}, fmt.Errorf("package.json: %w", err)
		}
		for _, d := range many {
			declared = append(declared, d.Name)
		}
	}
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
	nodeInputs := keep(files, func(n string) bool {
		return slices.Contains([]string{".nvmrc", ".node-version"}, n) || strings.HasPrefix(n, "patches/") ||
			slices.Contains([]string{"package.json", "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", "binding.gyp", ".npmrc", ".pnpmfile.cjs", "pnpmfile.cjs"}, path.Base(n))
	})
	r := Recipe{
		Inputs: nodeInputs, Install: [][]string{{manager, "install"}}, Start: []string{"node_modules/.bin/holon-serve", entry},
		Deploy: Deploy{Install: [][]string{{manager, "install"}}, Freeze: runtimecontract.Freeze{Dependencies: []string{nodeModules}}},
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

func keep(names []string, wanted func(string) bool) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !wanted(n) })
}
