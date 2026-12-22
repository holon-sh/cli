package recipe

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"testing/fstest"

	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/holon-sh/protocol/runtimecontract"
)

func TestRead(t *testing.T) {
	page := `{"scripts":{"build":"vite build"}}`
	modules := runtimecontract.Freeze{Dependencies: []string{"node_modules"}}
	node := []string{"node_modules/.bin/holon-serve"}
	npm := Deploy{Install: [][]string{{"npm", "install"}}, Freeze: modules}
	pnpmState := []string{"rm", "-f", "node_modules/.modules.yaml", "node_modules/.pnpm-workspace-state-v1.json"}
	pyPreDeploy := hookartifact.Command(protocol.Hook{Event: "pre-deploy", Path: "hooks/pre-deploy.py", Runtime: "python"})
	tsPreDeploy := hookartifact.Command(protocol.Hook{Event: "pre-deploy", Path: "hooks/pre-deploy.ts", Runtime: "node"})
	execPreDeploy := hookartifact.Command(protocol.Hook{Event: "pre-deploy", Path: "hooks/pre-deploy", Runtime: "executable"})
	for _, test := range []struct {
		name    string
		files   map[string]string
		modes   map[string]fs.FileMode
		want    Recipe
		wantErr bool
	}{
		{
			name: "pnpm declared, with no build",
			files: map[string]string{
				"go.mod": "", "main.go": "",
				".nvmrc": "22", ".node-version": "24", "web/.nvmrc": "20",
				"package.json": `{"packageManager":"pnpm@11.25.0","dependencies":{"holon-sh":"^0.0.1"}}`,
			},
			want: Recipe{
				Inputs: []string{".node-version", ".nvmrc", "package.json"}, Install: [][]string{{"pnpm", "install"}}, Serve: node,
				Deploy: Deploy{Install: [][]string{{"pnpm", "install"}}, Build: [][]string{pnpmState}, Freeze: modules},
			},
		},
		{
			name:  "pnpm by its lockfile",
			files: map[string]string{"package.json": `{"engines":{"node":">=99"},"scripts":{"build":"vite build"}}`, "pnpm-lock.yaml": ""},
			want: Recipe{
				Inputs: []string{"package.json", "pnpm-lock.yaml"}, Install: [][]string{{"pnpm", "install"}}, Build: [][]string{{"pnpm", "run", "build"}}, Serve: node,
				Deploy: Deploy{
					Install: [][]string{{"pnpm", "install", "--frozen-lockfile"}}, Build: [][]string{{"pnpm", "run", "build"}, pnpmState}, Freeze: modules,
				},
			},
		},
		{
			name:  "a declaration over the lockfile",
			files: map[string]string{"package.json": `{"devEngines":{"packageManager":[{"name":"npm"}]}}`, "pnpm-lock.yaml": ""},
			want:  Recipe{Inputs: []string{"package.json", "pnpm-lock.yaml"}, Install: [][]string{{"npm", "install"}}, Serve: node, Deploy: npm},
		},
		{
			name:  "npm otherwise, beside a Python version file",
			files: map[string]string{"package.json": "{}", ".python-version": "3.13\n"},
			want:  Recipe{Inputs: []string{"package.json"}, Install: [][]string{{"npm", "install"}}, Serve: node, Deploy: npm},
		},
		{
			name: "uv with a page, reinstalled when a manifest changes",
			files: map[string]string{
				"pyproject.toml": "", "server.py": "", "uv.lock": "", "package.json": page, ".python-version": "3.13\n", ".npmrc": "",
				"patches/left-pad.patch": "", "web/package.json": "{}", "web/main.ts": "",
			},
			want: Recipe{
				Inputs:  []string{".python-version", "pyproject.toml", "uv.lock", ".npmrc", "package.json", "patches/left-pad.patch", "web/package.json"},
				Install: [][]string{{"uv", "sync"}, {"npm", "install"}}, Build: [][]string{{"npm", "run", "build"}},
				Serve: []string{".venv/bin/python", "-m", "holon.serve"},
				Deploy: Deploy{
					Install: [][]string{{"uv", "sync", "--locked", "--no-dev"}, {"npm", "install"}},
					Build:   [][]string{{"npm", "run", "build"}, {"rm", "-rf", "node_modules"}},
					Freeze:  runtimecontract.Freeze{Dependencies: []string{".venv"}},
				},
			},
		},
		{
			name: "python with pre-deploy and other hooks keeps Deploy.Build clean",
			files: map[string]string{
				"pyproject.toml": "", "uv.lock": "", "package.json": page,
				"hooks/pre-deploy.py": "def run(): pass\n", "hooks/post-deploy.py": "def run(): pass\n",
				"hooks/pre-delete.py": "def run(): pass\n", "hooks/post-delete.py": "def run(): pass\n",
			},
			want: Recipe{
				Inputs:    []string{"pyproject.toml", "uv.lock", "package.json"},
				Install:   [][]string{{"uv", "sync"}, {"npm", "install"}},
				Build:     [][]string{{"npm", "run", "build"}},
				PreDeploy: pyPreDeploy,
				Serve:     []string{".venv/bin/python", "-m", "holon.serve"},
				Deploy: Deploy{
					Install: [][]string{{"uv", "sync", "--locked", "--no-dev"}, {"npm", "install"}},
					Build:   [][]string{{"npm", "run", "build"}, {"rm", "-rf", "node_modules"}},
					Freeze:  runtimecontract.Freeze{Dependencies: []string{".venv"}},
				},
			},
		},
		{
			name: "python with ts pre-deploy hook preserves node_modules",
			files: map[string]string{
				"pyproject.toml": "", "uv.lock": "", "package.json": page,
				"hooks/pre-deploy.ts": "export function run() {}\n",
			},
			want: Recipe{
				Inputs:    []string{"pyproject.toml", "uv.lock", "package.json"},
				Install:   [][]string{{"uv", "sync"}, {"npm", "install"}},
				Build:     [][]string{{"npm", "run", "build"}},
				PreDeploy: tsPreDeploy,
				Serve:     []string{".venv/bin/python", "-m", "holon.serve"},
				Deploy: Deploy{
					Install: [][]string{{"uv", "sync", "--locked", "--no-dev"}, {"npm", "install"}},
					Build:   [][]string{{"npm", "run", "build"}},
					Freeze:  runtimecontract.Freeze{Dependencies: []string{".venv", "node_modules"}},
				},
			},
		},
		{
			name: "python with pnpm and js post-deploy hook preserves node_modules and cleans pnpm state",
			files: map[string]string{
				"pyproject.toml": "", "uv.lock": "", "package.json": page, "pnpm-lock.yaml": "",
				"hooks/post-deploy.js": "export function run() {}\n",
			},
			want: Recipe{
				Inputs:  []string{"pyproject.toml", "uv.lock", "package.json", "pnpm-lock.yaml"},
				Install: [][]string{{"uv", "sync"}, {"pnpm", "install"}},
				Build:   [][]string{{"pnpm", "run", "build"}},
				Serve:   []string{".venv/bin/python", "-m", "holon.serve"},
				Deploy: Deploy{
					Install: [][]string{{"uv", "sync", "--locked", "--no-dev"}, {"pnpm", "install", "--frozen-lockfile"}},
					Build:   [][]string{{"pnpm", "run", "build"}, pnpmState},
					Freeze:  runtimecontract.Freeze{Dependencies: []string{".venv", "node_modules"}},
				},
			},
		},
		{
			name: "python without package.json and ts pre-deploy hook freezes only venv",
			files: map[string]string{
				"pyproject.toml": "", "uv.lock": "",
				"hooks/pre-deploy.ts": "export function run() {}\n",
			},
			want: Recipe{
				Inputs:    []string{"pyproject.toml", "uv.lock"},
				Install:   [][]string{{"uv", "sync"}},
				PreDeploy: tsPreDeploy,
				Serve:     []string{".venv/bin/python", "-m", "holon.serve"},
				Deploy: Deploy{
					Install: [][]string{{"uv", "sync", "--locked", "--no-dev"}},
					Freeze:  runtimecontract.Freeze{Dependencies: []string{".venv"}},
				},
			},
		},
		{
			name:  "node with ts pre-deploy keeps Deploy.Build clean",
			files: map[string]string{"package.json": page, "hooks/pre-deploy.ts": "export function run() {}\n"},
			want: Recipe{
				Inputs: []string{"package.json"}, Install: [][]string{{"npm", "install"}},
				Build: [][]string{{"npm", "run", "build"}}, PreDeploy: tsPreDeploy, Serve: node,
				Deploy: Deploy{Install: [][]string{{"npm", "install"}}, Build: [][]string{{"npm", "run", "build"}}, Freeze: modules},
			},
		},
		{
			name:  "executable pre-deploy",
			files: map[string]string{"package.json": "{}", "hooks/pre-deploy": "#!/bin/sh\nexit 0\n"},
			modes: map[string]fs.FileMode{"hooks/pre-deploy": 0o755},
			want:  Recipe{Inputs: []string{"package.json"}, Install: [][]string{{"npm", "install"}}, PreDeploy: execPreDeploy, Serve: node, Deploy: npm},
		},
		{
			name:  "only non-pre-deploy hooks leave Build empty",
			files: map[string]string{"package.json": "{}", "hooks/post-deploy.js": "export function run() {}\n", "hooks/pre-delete.js": "export function run() {}\n"},
			want:  Recipe{Inputs: []string{"package.json"}, Install: [][]string{{"npm", "install"}}, Serve: node, Deploy: npm},
		},
		{name: "non-executable hook", files: map[string]string{"package.json": "{}", "hooks/pre-deploy": "#!/bin/sh\n"}, wantErr: true},
		{name: "unsupported lifecycle event", files: map[string]string{"package.json": "{}", "hooks/pre-install.py": "def run(): pass\n"}, wantErr: true},
		{name: "nested hook directory", files: map[string]string{"package.json": "{}", "hooks/1.0.0/pre-deploy.py": "def run(): pass\n"}, wantErr: true},
		{name: "yarn", files: map[string]string{"package.json": `{"packageManager":"yarn@4.5.0"}`}, wantErr: true},
		{name: "another manager's lockfile, beside uv", files: map[string]string{"uv.lock": "", "package.json": "{}", "yarn.lock": ""}, wantErr: true},
		{name: "two managers", files: map[string]string{"package.json": `{"packageManager":"pnpm@11.25.0","engines":{"npm":">=10"}}`}, wantErr: true},
		{name: "pip", files: map[string]string{"requirements.txt": "holon-sh\n", "server.py": "", "package.json": "{}"}, wantErr: true},
		{name: "no project", files: map[string]string{"server.ts": ""}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := fstest.MapFS{}
			for name, data := range test.files {
				source[name] = &fstest.MapFile{Data: []byte(data), Mode: test.modes[name]}
			}
			got, err := Read(source)
			if (err != nil) != test.wantErr || !test.wantErr && !reflect.DeepEqual(got, test.want) {
				t.Fatalf("recipe = %+v, err = %v; want %+v, err=%t", got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestNodeHookPreservesExitCode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks", "pre-deploy.ts"), []byte("export function run() { process.exitCode = 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	argv := hookartifact.Command(protocol.Hook{Event: "pre-deploy", Path: "hooks/pre-deploy.ts", Runtime: "node"})
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
	cmd.Dir = dir
	if err := cmd.Run(); err == nil {
		t.Fatal("node hook with process.exitCode = 1 exited 0")
	}
}
