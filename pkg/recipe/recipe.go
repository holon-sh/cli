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

const nodeHook = `const {pathToFileURL} = await import('node:url');
const hook = await import(pathToFileURL(process.argv[1]).href);
if (typeof hook.run !== 'function') throw new Error('Hook must export run()');
await hook.run();
await Promise.all([new Promise(resolve => process.stdout.write("", resolve)), new Promise(resolve => process.stderr.write("", resolve))]);
process.exit(0);
`

const pythonHook = `import asyncio, importlib.util, inspect, os, sys
sys.path.insert(0, os.getcwd())
spec = importlib.util.spec_from_file_location('_holon_hook', sys.argv[1])
module = importlib.util.module_from_spec(spec)
sys.modules[spec.name] = module
spec.loader.exec_module(module)
handler = getattr(module, 'run', None)
if not callable(handler):
    raise TypeError('Hook must define run()')
result = handler()
if inspect.isawaitable(result):
    async def finish():
        await result
    asyncio.run(finish())
sys.stdout.flush()
sys.stderr.flush()
os._exit(0)
`

func HookCommand(h protocol.Hook) []string {
	switch h.Runtime {
	case "python":
		return []string{".venv/bin/python", "-B", "-c", pythonHook, h.Path}
	case "node":
		return []string{"node", "--input-type=module", "--eval", nodeHook, h.Path}
	default:
		return []string{"./" + h.Path}
	}
}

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
	r, err := readProject(source, files)
	if err != nil {
		return Recipe{}, err
	}
	hooks, err := hookartifact.Discover(source)
	if err != nil {
		return Recipe{}, err
	}
	if i := slices.IndexFunc(hooks, func(h protocol.Hook) bool { return h.Event == "pre-deploy" }); i >= 0 {
		r.Build = slices.Concat(r.Build, [][]string{HookCommand(hooks[i])})
	}
	return r, nil
}

func readProject(source fs.FS, files []string) (Recipe, error) {
	if python := keep([]string{"pyproject.toml", "requirements.txt", "poetry.lock", "pdm.lock", "uv.lock"}, func(n string) bool { return slices.Contains(files, n) }); len(python) > 0 {
		if !slices.Contains(files, "uv.lock") {
			return Recipe{}, fmt.Errorf("found %s but no uv.lock: Python projects install with uv from a pyproject.toml and its uv.lock", strings.Join(python, ", "))
		}
		page, err := node(source, files)
		pyInputs := keep(files, func(n string) bool {
			return path.Base(n) == "pyproject.toml" || slices.Contains([]string{"uv.lock", "uv.toml", ".python-version"}, n)
		})
		r := Recipe{
			Inputs: append(pyInputs, page.Inputs...), Install: append([][]string{{"uv", "sync"}}, page.Install...),
			Build: page.Build, Serve: []string{".venv/bin/python", "-m", "holon.serve"},
			Deploy: Deploy{Install: append([][]string{{"uv", "sync", "--locked", "--no-dev"}}, page.Deploy.Install...), Freeze: runtimecontract.Freeze{Dependencies: []string{".venv"}}},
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
