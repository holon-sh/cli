package scaffold

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/typegen"
)

func TestWriteBesideAProject(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "billing")
	testfiles.Write(t, dir, map[string]string{
		"pyproject.toml": "[project]\nname = \"billing\"\n",
		".gitignore":     ".venv\n",
		"package.json":   "{\n  \"name\": \"billing\",\n  \"scripts\": {\n    \"build\": \"\"\n  },\n  \"devDependencies\": {\n    \"vite\": \"^7.0.0\"\n  }\n}\n",
	})
	project := Project{Dir: dir, Language: "py", Name: "com.example/billing"}
	if err := project.Check(); err != nil {
		t.Fatal(err)
	}
	created, changed, notes, err := project.Write()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(created, "server.py") || slices.Contains(created, ".python-version") || !slices.Equal(changed, []string{".gitignore", "package.json"}) {
		t.Errorf("created %v, changed %v", created, changed)
	}
	if ignore := testfiles.Read(t, dir, ".gitignore"); !strings.HasPrefix(ignore, ".venv\n__pycache__/\n") {
		t.Errorf(".gitignore:\n%s", ignore)
	}
	if len(notes) != 1 {
		t.Errorf("notes = %v", notes)
	}
}

func TestCheckRefusesWhatHolonWouldNotRun(t *testing.T) {
	for _, test := range []struct {
		name, language string
		files          map[string]string
	}{
		{"start script", "ts", map[string]string{"package.json": `{"scripts": {"start": "node app.js"}}`}},
		{"poetry", "py", map[string]string{"pyproject.toml": "", "poetry.lock": ""}},
		{"server entry", "py", map[string]string{"pyproject.toml": "", "src/server.py": "import mcp"}},
		{"no manifest", "py", map[string]string{"package.json": "{}"}},
		{"go package", "go", map[string]string{"go.mod": "module m\n", "main.go": "package main"}},
		{"old mcp server range", "ts", map[string]string{"package.json": `{"dependencies":{"@modelcontextprotocol/server":"^2.4.0"}}`}},
		{"old mcp server hyphen range", "ts", map[string]string{"package.json": `{"dependencies":{"@modelcontextprotocol/server":"2.4 - 2.8"}}`}},
		{"old holon-sh pin", "ts", map[string]string{"package.json": `{"dependencies":{"holon-sh":"0.0.1-dev.55"}}`}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, test.files)
			if err := (Project{Dir: dir, Language: test.language, Name: "com.example/a"}).Check(); err == nil {
				t.Error("Check accepted the project")
			}
		})
	}
}

func TestCheckAcceptsCurrentTypeScriptDependencies(t *testing.T) {
	for _, spec := range []string{"^2.6.0", ">2.5 <3", ">=2.4.0 ^2.6.0", "latest", "*"} {
		t.Run(spec, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, map[string]string{"package.json": `{"dependencies":{"@modelcontextprotocol/server":"` + spec + `"}}`})
			if err := (Project{Dir: dir, Language: "ts", Name: "com.example/app"}).Check(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestScaffoldedTsconfigChecksTsImportsAndSrc(t *testing.T) {
	nodeModules, err := filepath.Abs("../../tooling/typescript/node_modules")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "orders")
	if _, _, _, err := (Project{Dir: dir, Language: "ts", Name: "com.example/orders"}).Write(); err != nil {
		t.Fatal(err)
	}
	for _, remove := range []string{"server.ts", "vite.config.ts", "ui"} {
		if err := os.RemoveAll(filepath.Join(dir, remove)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(nodeModules, filepath.Join(dir, "node_modules")); err != nil {
		t.Fatal(err)
	}
	testfiles.Write(t, dir, map[string]string{
		"src/helper.ts": "export const answer: number = 42;\n",
		"main.ts":       "import { answer } from \"./src/helper.ts\";\nexport const n: number = answer;\n",
	})
	runTSC := func() ([]byte, error) {
		cmd := exec.CommandContext(t.Context(), "node", typegen.CheckArgs(typegen.CheckSpec{Language: "typescript", HasConfig: true})...)
		cmd.Dir = dir
		return cmd.CombinedOutput()
	}
	if out, err := runTSC(); err != nil {
		t.Fatalf("tsc rejected valid .ts import: %v\n%s", err, out)
	}
	testfiles.Write(t, dir, map[string]string{"src/helper.ts": "export const answer: number = \"wrong\";\n"})
	if out, err := runTSC(); err == nil {
		t.Fatalf("tsc ignored type error under src/\n%s", out)
	}
}

func TestWriteScaffoldsAnAppInEachLanguage(t *testing.T) {
	for _, lang := range Languages {
		t.Run(lang, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "orders")
			created, _, _, err := (Project{Dir: dir, Language: lang, Name: "io.github.acme/orders"}).Write()
			if err != nil {
				t.Fatal(err)
			}
			if server := testfiles.Read(t, dir, "server."+lang); slices.Contains(created, "server.json") || !strings.Contains(server, `"io.github.acme/orders"`) || !strings.Contains(server, `"The orders app"`) {
				t.Fatalf("created %v with server:\n%s", created, server)
			}
			if lang == typegen.TargetTS {
				pkg := testfiles.Read(t, dir, "package.json")
				if !strings.Contains(pkg, `"holon-sh"`) || !strings.Contains(pkg, `"@modelcontextprotocol/server"`) || strings.Contains(pkg, `"zod"`) {
					t.Errorf("ts package.json:\n%s", pkg)
				}
			}
			if lang == typegen.TargetPy {
				deps, _ := (Project{Dir: dir, Language: lang, Name: "io.github.acme/orders"}).PythonRequirements()
				if !slices.Equal(deps, []string{"holon-sh>=0.0.1.dev74"}) {
					t.Errorf("PythonRequirements deps = %v", deps)
				}
			}
		})
	}
}

func TestWriteScaffoldsGoDockerfileAndDockerignore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{
			name:  "npm app",
			files: map[string]string{"go.mod": "module example.com/orders\n\ngo 1.27.0\n", ".dockerignore": ".env\n"},
			want:  []string{`LABEL io.modelcontextprotocol.server.name="io.github.acme/orders"`, "RUN npm run build"},
		},
		{
			name: "pnpm workspace project with uv.lock",
			files: map[string]string{
				"go.mod":              "module example.com/orders\n\ngo 1.27.0\n",
				"pyproject.toml":      "[project]\nname = \"orders\"\n",
				"uv.lock":             "version = 1\n",
				"package.json":        `{"name":"orders","private":true,"dependencies":{"vite":"catalog:"}}`,
				"pnpm-workspace.yaml": "catalog:\n  vite: ^8.3.7\n",
			},
			want: []string{"pnpm install --frozen-lockfile", "RUN pnpm run build"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "orders")
			testfiles.Write(t, dir, tc.files)
			project := Project{Dir: dir, Language: "go", Name: "io.github.acme/orders"}
			if err := project.Check(); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := project.Write(); err != nil {
				t.Fatal(err)
			}
			dockerfile := testfiles.Read(t, dir, "Dockerfile")
			for _, want := range tc.want {
				if !strings.Contains(dockerfile, want) {
					t.Errorf("Dockerfile missing %q:\n%s", want, dockerfile)
				}
			}
			if ignore := testfiles.Read(t, dir, ".dockerignore"); !strings.HasPrefix(ignore, tc.files[".dockerignore"]) || !strings.Contains(ignore, "node_modules/") {
				t.Errorf(".dockerignore:\n%s", ignore)
			}
		})
	}
}

func TestDetectIgnoresProjectManifestOnlyDirectory(t *testing.T) {
	for _, name := range []string{"holon.yaml", "holon.yml"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, map[string]string{name: "origin: acme.holon.tools\n"})
			langs, existing, err := Detect(dir)
			if err != nil {
				t.Fatal(err)
			}
			if existing || !slices.Equal(langs, Languages) {
				t.Fatalf("Detect(%s-only) = (%v, %t), want (%v, false)", name, langs, existing, Languages)
			}
			if err := (Project{Dir: dir, Language: "py", Name: "io.github.acme/orders"}).Check(); err != nil {
				t.Fatalf("Check(%s-only) = %v", name, err)
			}
			testfiles.Write(t, dir, map[string]string{"notes.txt": "keep\n"})
			langs, existing, err = Detect(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !existing || len(langs) != 0 {
				t.Fatalf("Detect(%s + notes.txt) = (%v, %t), want ([], true)", name, langs, existing)
			}
		})
	}
}
