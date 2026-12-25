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

type Recipe struct {
	Inputs    []string
	Install   [][]string
	Compile   [][]string
	Build     [][]string
	PreDeploy []string
	Serve     []string
	Deploy    Deploy
}

func (r Recipe) Prepare(page bool) [][]string {
	if page {
		return slices.Concat(r.Build, r.Compile)
	}
	return slices.Clone(r.Compile)
}

func (r Recipe) Start(entry string) []string {
	if len(r.Compile) > 0 {
		return slices.Clone(r.Serve)
	}
	return slices.Concat(r.Serve, []string{entry})
}

type Deploy struct {
	Install [][]string
	Build   [][]string
	Freeze  runtimecontract.Freeze
}

func Read(source fs.FS) (Recipe, error) {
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
	r, err := readProject(source, files, hasNodeHook)
	if err != nil {
		return Recipe{}, err
	}
	if i := slices.IndexFunc(hooks, func(h protocol.Hook) bool { return h.Event == "pre-deploy" }); i >= 0 {
		r.PreDeploy = hookartifact.Command(hooks[i])
	}
	return r, nil
}

// readProject reads the project of the server entry in files. A project without an entry goes by its package files, where
// Python comes before Go and Go before Node.js.
func readProject(source fs.FS, files []string, hasNodeHook bool) (Recipe, error) {
	serves := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return slices.Contains(files, n) || slices.Contains(files, "src/"+n) })
	}
	hasGo := slices.Contains(files, "go.mod")
	if python := keep([]string{"pyproject.toml", "requirements.txt", "poetry.lock", "pdm.lock", "uv.lock"}, func(n string) bool { return slices.Contains(files, n) }); len(python) > 0 && (!hasGo || !serves("server.go")) {
		if !slices.Contains(files, "uv.lock") {
			return Recipe{}, fmt.Errorf("found %s but no uv.lock: Python projects install with uv from a pyproject.toml and its uv.lock", strings.Join(python, ", "))
		}
		page, err := node(source, files)
		pyInputs := keep(files, func(n string) bool {
			return path.Base(n) == "pyproject.toml" || slices.Contains([]string{"uv.lock", "uv.toml", ".python-version"}, n)
		})
		r := Recipe{
			Inputs: pyInputs, Install: [][]string{{"uv", "sync"}}, Serve: []string{".venv/bin/python", "-m", "holon.serve"},
			Deploy: Deploy{Install: [][]string{{"uv", "sync", "--locked", "--no-dev"}}, Freeze: runtimecontract.Freeze{Dependencies: []string{".venv"}}},
		}
		return withPage(r, page, hasNodeHook), err
	}
	if hasGo && !serves("server.ts", "server.js") {
		page, err := node(source, files)
		goInputs := keep(files, func(n string) bool {
			return slices.Contains([]string{"go.mod", "go.sum"}, path.Base(n)) || slices.Contains([]string{"go.work", "go.work.sum"}, n)
		})
		r := Recipe{
			Inputs:  goInputs,
			Install: [][]string{{"go", "mod", "download"}},
			Compile: [][]string{{"go", "build", "-buildvcs=false", "-trimpath", "-o", ".holon/server", "."}},
			Serve:   []string{".holon/server"},
			Deploy: Deploy{
				Install: [][]string{{"go", "mod", "download"}},
				Build:   [][]string{{"go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w", "-o", ".holon/server", "."}},
				Freeze:  runtimecontract.Freeze{Dependencies: []string{".holon/server"}},
			},
		}
		return withPage(r, page, hasNodeHook), err
	}
	if !slices.Contains(files, "package.json") {
		return Recipe{}, errors.New("found neither go.mod, package.json nor pyproject.toml")
	}
	return node(source, files)
}

func withPage(r, page Recipe, hasNodeHook bool) Recipe {
	r.Inputs = append(r.Inputs, page.Inputs...)
	r.Install = append(r.Install, page.Install...)
	r.Build = page.Build
	r.Deploy.Install = append(r.Deploy.Install, page.Deploy.Install...)
	if page.Install != nil {
		if hasNodeHook {
			r.Deploy.Build = slices.Concat(page.Deploy.Build, r.Deploy.Build)
			r.Deploy.Freeze.Dependencies = append(r.Deploy.Freeze.Dependencies, page.Deploy.Freeze.Dependencies...)
		} else {
			r.Deploy.Build = slices.Concat(page.Build, [][]string{{"rm", "-rf", "node_modules"}}, r.Deploy.Build)
		}
	}
	return r
}

func node(source fs.FS, files []string) (Recipe, error) {
	if !slices.Contains(files, "package.json") {
		return Recipe{}, nil
	}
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
		Inputs: nodeInputs, Install: [][]string{{manager, "install"}}, Serve: []string{"node_modules/.bin/holon-serve"},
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

func keep(names []string, wanted func(string) bool) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !wanted(n) })
}
