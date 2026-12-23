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
	if !slices.Contains(created, "server.py") || !slices.Contains(created, "server.json") || slices.Contains(created, ".python-version") || !slices.Equal(changed, []string{".gitignore", "package.json"}) {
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
		{"existing server.json", "py", map[string]string{"pyproject.toml": "", "server.json": "{}"}},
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

func TestWriteScaffoldsServerDescriptorForAllLanguages(t *testing.T) {
	for _, lang := range Languages {
		t.Run(lang, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "orders")
			created, _, _, err := (Project{Dir: dir, Language: lang, Name: "io.github.acme/orders"}).Write()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(created, "server.json") {
				t.Fatalf("created = %v, want server.json", created)
			}
			desc, err := typegen.Descriptor(dir)
			if err != nil {
				t.Fatalf("Descriptor: %v", err)
			}
			if desc == nil || desc.Name != "io.github.acme/orders" || desc.Version != "0.1.0" || desc.Description != "The orders app" {
				t.Fatalf("descriptor = %+v", desc)
			}
		})
	}
}

func TestWriteScaffoldsGoDockerfileAndDockerignore(t *testing.T) {
	for _, tc := range []struct {
		name, dirName string
		files         map[string]string
		want          []string
		forbid        []string
	}{
		{
			name:    "npm app with colliding directory name src",
			dirName: "src",
			files:   map[string]string{"go.mod": "module example.com/src\n\ngo 1.27.0\n", ".dockerignore": ".env\n"},
			want: []string{
				`LABEL io.modelcontextprotocol.server.name="io.github.acme/src"`,
				"COPY . .",
				"RUN npm run build",
				"COPY --from=page /src/dist/mcp ./dist/mcp",
				"COPY --from=page /src/dist/web /app/dist/web",
				"go build -trimpath -o /out/server .",
				"COPY --from=build /out/server /app/server",
				`ENTRYPOINT ["/app/server"]`,
			},
			forbid: []string{"-o /src", "/app/src"},
		},
		{
			name:    "pnpm workspace project with uv.lock and colliding directory name dist",
			dirName: "dist",
			files: map[string]string{
				"go.mod":              "module example.com/dist\n\ngo 1.27.0\n",
				"pyproject.toml":      "[project]\nname = \"dist\"\n",
				"uv.lock":             "version = 1\n",
				"package.json":        `{"name":"dist","private":true,"dependencies":{"vite":"catalog:"}}`,
				"pnpm-workspace.yaml": "catalog:\n  vite: ^8.3.7\n",
			},
			want: []string{
				"RUN npm install -g pnpm",
				"pnpm install --frozen-lockfile",
				"RUN pnpm run build",
				"go build -trimpath -o /out/server .",
				`ENTRYPOINT ["/app/server"]`,
			},
			forbid: []string{"npm ci", "RUN npm run build", "-o /dist", "/app/dist\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), tc.dirName)
			testfiles.Write(t, dir, tc.files)
			project := Project{Dir: dir, Language: "go", Name: "io.github.acme/" + tc.dirName}
			if err := project.Check(); err != nil {
				t.Fatal(err)
			}
			created, changed, _, err := project.Write()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(created, "Dockerfile") {
				t.Fatalf("created=%v, want Dockerfile", created)
			}
			if tc.files[".dockerignore"] != "" && !slices.Contains(changed, ".dockerignore") {
				t.Fatalf("changed=%v, want .dockerignore", changed)
			}
			dockerfile := testfiles.Read(t, dir, "Dockerfile")
			for _, want := range tc.want {
				if !strings.Contains(dockerfile, want) {
					t.Errorf("Dockerfile missing %q:\n%s", want, dockerfile)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(dockerfile, bad) {
					t.Errorf("Dockerfile unexpectedly contains %q:\n%s", bad, dockerfile)
				}
			}
			if tc.files[".dockerignore"] != "" {
				if ignore := testfiles.Read(t, dir, ".dockerignore"); !strings.HasPrefix(ignore, ".env\n.git/\nnode_modules/\ndist/\n") {
					t.Errorf(".dockerignore:\n%s", ignore)
				}
			}
		})
	}
}
