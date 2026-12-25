package recipe

import (
	"io/fs"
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
	built := Deploy{Install: npm.Install, Build: [][]string{{"npm", "run", "build"}}, Freeze: modules}
	pnpmState := []string{"rm", "-f", "node_modules/.modules.yaml", "node_modules/.pnpm-workspace-state-v1.json"}
	goCompile := []string{"go", "build", "-buildvcs=false", "-trimpath", "-o", ".holon/server", "."}
	goDeployBuild := []string{"go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w", "-o", ".holon/server", "."}
	goServe := []string{".holon/server"}
	goBinary := runtimecontract.Freeze{Dependencies: []string{".holon/server"}}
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
				"Cargo.toml": "", "main.rs": "",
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
			name: "go alone",
			files: map[string]string{
				"go.mod": "", "go.sum": "", "go.work": "", "go.work.sum": "", "sub/go.mod": "", "server.go": "",
			},
			want: Recipe{
				Inputs:  []string{"go.mod", "go.sum", "go.work", "go.work.sum", "sub/go.mod"},
				Install: [][]string{{"go", "mod", "download"}},
				Compile: [][]string{goCompile},
				Serve:   goServe,
				Deploy: Deploy{
					Install: [][]string{{"go", "mod", "download"}},
					Build:   [][]string{goDeployBuild},
					Freeze:  goBinary,
				},
			},
		},
		{
			name: "go with a page drops node_modules on deploy",
			files: map[string]string{
				"go.mod": "", "go.sum": "", "server.go": "", "package.json": page, ".npmrc": "",
			},
			want: Recipe{
				Inputs:  []string{"go.mod", "go.sum", ".npmrc", "package.json"},
				Install: [][]string{{"go", "mod", "download"}, {"npm", "install"}},
				Compile: [][]string{goCompile},
				Build:   [][]string{{"npm", "run", "build"}},
				Serve:   goServe,
				Deploy: Deploy{
					Install: [][]string{{"go", "mod", "download"}, {"npm", "install"}},
					Build:   [][]string{{"npm", "run", "build"}, {"rm", "-rf", "node_modules"}, goDeployBuild},
					Freeze:  goBinary,
				},
			},
		},
		{
			name: "go with ts pre-deploy hook preserves node_modules",
			files: map[string]string{
				"go.mod": "", "go.sum": "", "package.json": page,
				"hooks/pre-deploy.ts": "export function run() {}\n",
			},
			want: Recipe{
				Inputs:    []string{"go.mod", "go.sum", "package.json"},
				Install:   [][]string{{"go", "mod", "download"}, {"npm", "install"}},
				Compile:   [][]string{goCompile},
				Build:     [][]string{{"npm", "run", "build"}},
				PreDeploy: tsPreDeploy,
				Serve:     goServe,
				Deploy: Deploy{
					Install: [][]string{{"go", "mod", "download"}, {"npm", "install"}},
					Build:   [][]string{{"npm", "run", "build"}, goDeployBuild},
					Freeze:  runtimecontract.Freeze{Dependencies: []string{".holon/server", "node_modules"}},
				},
			},
		},
		{
			name: "go with pnpm and js post-deploy hook preserves node_modules and cleans pnpm state",
			files: map[string]string{
				"go.mod": "", "package.json": page, "pnpm-lock.yaml": "",
				"hooks/post-deploy.js": "export function run() {}\n",
			},
			want: Recipe{
				Inputs:  []string{"go.mod", "package.json", "pnpm-lock.yaml"},
				Install: [][]string{{"go", "mod", "download"}, {"pnpm", "install"}},
				Compile: [][]string{goCompile},
				Build:   [][]string{{"pnpm", "run", "build"}},
				Serve:   goServe,
				Deploy: Deploy{
					Install: [][]string{{"go", "mod", "download"}, {"pnpm", "install", "--frozen-lockfile"}},
					Build:   [][]string{{"pnpm", "run", "build"}, pnpmState, goDeployBuild},
					Freeze:  runtimecontract.Freeze{Dependencies: []string{".holon/server", "node_modules"}},
				},
			},
		},
		{
			name: "go without package.json and ts pre-deploy hook freezes only server",
			files: map[string]string{
				"go.mod": "", "hooks/pre-deploy.ts": "export function run() {}\n",
			},
			want: Recipe{
				Inputs:    []string{"go.mod"},
				Install:   [][]string{{"go", "mod", "download"}},
				Compile:   [][]string{goCompile},
				PreDeploy: tsPreDeploy,
				Serve:     goServe,
				Deploy: Deploy{
					Install: [][]string{{"go", "mod", "download"}},
					Build:   [][]string{goDeployBuild},
					Freeze:  goBinary,
				},
			},
		},
		{
			name:  "typescript server beside a go.mod",
			files: map[string]string{"go.mod": "", "go.sum": "", "package.json": page, "server.ts": ""},
			want:  Recipe{Inputs: []string{"package.json"}, Install: [][]string{{"npm", "install"}}, Build: [][]string{{"npm", "run", "build"}}, Serve: node, Deploy: built},
		},
		{
			name:  "typescript server in src beside a go.mod",
			files: map[string]string{"go.mod": "", "package.json": page, "src/server.ts": ""},
			want:  Recipe{Inputs: []string{"package.json"}, Install: [][]string{{"npm", "install"}}, Build: [][]string{{"npm", "run", "build"}}, Serve: node, Deploy: built},
		},
		{
			name:  "python server beside a go tool in src",
			files: map[string]string{"go.mod": "", "src/server.go": "", "pyproject.toml": "", "uv.lock": "", "server.py": ""},
			want: Recipe{
				Inputs: []string{"pyproject.toml", "uv.lock"}, Install: [][]string{{"uv", "sync"}}, Serve: []string{".venv/bin/python", "-m", "holon.serve"},
				Deploy: Deploy{Install: [][]string{{"uv", "sync", "--locked", "--no-dev"}}, Freeze: runtimecontract.Freeze{Dependencies: []string{".venv"}}},
			},
		},
		{
			name:  "go server beside a pyproject.toml",
			files: map[string]string{"go.mod": "", "pyproject.toml": "", "uv.lock": "", "server.go": ""},
			want: Recipe{
				Inputs:  []string{"go.mod"},
				Install: [][]string{{"go", "mod", "download"}},
				Compile: [][]string{goCompile},
				Serve:   goServe,
				Deploy: Deploy{
					Install: [][]string{{"go", "mod", "download"}},
					Build:   [][]string{goDeployBuild},
					Freeze:  goBinary,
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
		{name: "another manager's lockfile, beside go", files: map[string]string{"go.mod": "", "package.json": "{}", "yarn.lock": ""}, wantErr: true},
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

func TestPrepareAndStart(t *testing.T) {
	goRecipe := Recipe{
		Compile: [][]string{{"go", "build", "-buildvcs=false", "-trimpath", "-o", ".holon/server", "."}},
		Build:   [][]string{{"npm", "run", "build"}},
		Serve:   []string{".holon/server"},
	}
	if got := goRecipe.Prepare(false); !reflect.DeepEqual(got, goRecipe.Compile) {
		t.Fatalf("go Prepare(false) = %v, want %v", got, goRecipe.Compile)
	}
	if got, want := goRecipe.Prepare(true), [][]string{{"npm", "run", "build"}, goRecipe.Compile[0]}; !reflect.DeepEqual(got, want) {
		t.Fatalf("go Prepare(true) = %v, want %v", got, want)
	}
	if got := goRecipe.Start("server.go"); !reflect.DeepEqual(got, []string{".holon/server"}) {
		t.Fatalf("go Start = %v, want [.holon/server]", got)
	}

	pyRecipe := Recipe{
		Build: [][]string{{"npm", "run", "build"}},
		Serve: []string{".venv/bin/python", "-m", "holon.serve"},
	}
	if got := pyRecipe.Prepare(false); got != nil {
		t.Fatalf("python Prepare(false) = %v, want nil", got)
	}
	if got := pyRecipe.Prepare(true); !reflect.DeepEqual(got, pyRecipe.Build) {
		t.Fatalf("python Prepare(true) = %v, want %v", got, pyRecipe.Build)
	}
	if got, want := pyRecipe.Start("src/server.py"), []string{".venv/bin/python", "-m", "holon.serve", "src/server.py"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("python Start = %v, want %v", got, want)
	}
}
