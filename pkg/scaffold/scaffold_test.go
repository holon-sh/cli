package scaffold

import (
	"encoding/json"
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
	testfiles.OK(t, project.Check())
	created, changed, notes, err := project.Write()
	testfiles.OK(t, err)
	if !slices.Contains(created, "server.py") || slices.Contains(created, ".python-version") || !slices.Equal(changed, []string{".gitignore", "package.json"}) {
		t.Errorf("created %v, changed %v", created, changed)
	}
	if ignore := testfiles.Read(t, dir, ".gitignore"); !strings.HasPrefix(ignore, ".venv\n__pycache__/\n") || len(notes) != 1 {
		t.Errorf(".gitignore:\n%s\nnotes = %v", ignore, notes)
	}
}

func TestCheckRefusesWhatHolonWouldNotRun(t *testing.T) {
	for _, tc := range []struct {
		name, language string
		noPage, wantOK bool
		files          map[string]string
	}{
		{"start script", "ts", false, false, map[string]string{"package.json": `{"scripts": {"start": "node app.js"}}`}},
		{"poetry", "py", false, false, map[string]string{"pyproject.toml": "", "poetry.lock": ""}},
		{"server entry", "py", false, false, map[string]string{"pyproject.toml": "", "src/server.py": "import mcp"}},
		{"no manifest", "py", false, false, map[string]string{"package.json": "{}"}},
		{"go package", "go", false, false, map[string]string{"go.mod": "module m\n", "main.go": "package main"}},
		{"existing page ui", "ts", false, false, map[string]string{"package.json": "{}", "ui/main.ts": "keep"}},
		{"existing vite config", "go", false, false, map[string]string{"go.mod": "module m\n", "vite.config.js": "export default {};\n"}},
		{"no-page beside existing ui", "go", true, true, map[string]string{"go.mod": "module m\n", "vite.config.ts": "export default {};\n", "ui/main.ts": "keep"}},
	} {
		dir := filepath.Join(t.TempDir(), "work[2026]", "orders")
		testfiles.Write(t, dir, tc.files)
		err := (Project{Dir: dir, Language: tc.language, Name: "com.example/a", NoPage: tc.noPage}).Check()
		if (err == nil) != tc.wantOK {
			t.Errorf("%s: Check() = %v, wantOK = %t", tc.name, err, tc.wantOK)
		}
	}
}

func TestWriteScaffoldsAnAppInEachLanguage(t *testing.T) {
	nodeModules, err := filepath.Abs("../../tooling/typescript/node_modules")
	testfiles.OK(t, err)
	runCmd := func(dir, name string, env, args []string) ([]byte, error) {
		cmd := exec.CommandContext(t.Context(), name, args...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
		return cmd.CombinedOutput()
	}
	countIgnoreLine := func(dir, want string) (n int) {
		for line := range strings.Lines(testfiles.Read(t, dir, ".gitignore")) {
			if strings.TrimSpace(line) == want {
				n++
			}
		}
		return n
	}
	for _, lang := range Languages {
		t.Run(lang, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "orders")
			created, _, _, err := (Project{Dir: dir, Language: lang, Name: "io.github.acme/orders"}).Write()
			testfiles.OK(t, err)
			if server := testfiles.Read(t, dir, "server."+lang); slices.Contains(created, "server.json") || !strings.Contains(server, `"io.github.acme/orders"`) || !strings.Contains(server, `"The orders app"`) {
				t.Fatalf("created %v with server:\n%s", created, server)
			}
			noPageDir := filepath.Join(t.TempDir(), "orders")
			noPageCreated, _, notes, err := (Project{Dir: noPageDir, Language: lang, Name: "io.github.acme/orders", NoPage: true}).Write()
			testfiles.OK(t, err)
			if len(notes) != 0 || slices.Contains(noPageCreated, "vite.config.ts") || slices.Contains(noPageCreated, "ui/main.ts") {
				t.Fatalf("no-page created=%v notes=%v", noPageCreated, notes)
			}
			if server := testfiles.Read(t, noPageDir, "server."+lang); strings.Contains(strings.ToLower(server), "page") {
				t.Errorf("server.%s still references page:\n%s", lang, server)
			}
			if countIgnoreLine(dir, ".env") != 1 {
				t.Errorf("%s .gitignore:\n%s", lang, testfiles.Read(t, dir, ".gitignore"))
			}
			if countIgnoreLine(noPageDir, ".env") != 1 || countIgnoreLine(noPageDir, "dist/") != 0 {
				t.Errorf("%s --no-page .gitignore:\n%s", lang, testfiles.Read(t, noPageDir, ".gitignore"))
			}
			rules, err := typegen.ReadSourceRules(noPageDir)
			testfiles.OK(t, err)
			if ignored, _, err := rules.Ignored(filepath.Join(noPageDir, ".env"), false); err != nil || !ignored {
				t.Errorf("%s --no-page .env ignored = (%t, %v), want (true, nil)", lang, ignored, err)
			}
			switch lang {
			case typegen.TargetGo:
				testfiles.Write(t, dir, map[string]string{
					"go.mod": strings.Replace(testfiles.Read(t, "../..", "go.mod"), "module github.com/holon-sh/cli\n", "module example.com/orders\n", 1),
					"go.sum": testfiles.Read(t, "../..", "go.sum"),
					"server_test.go": `package main
import "testing"
import "github.com/holon-sh/sdk-go/holontest"
func TestGreet(t *testing.T) {
	if got, err := holontest.Call(t.Context(), holontest.New(t, app), greet, person{Name: "Ada"}); err != nil || got != "Hello, Ada!" {
		t.Fatalf("greet = %q, %v", got, err)
	}
}
`,
				})
				if out, err := runCmd(dir, "go", []string{"GOWORK=off"}, []string{"test", "."}); err != nil {
					t.Fatalf("go test scaffolded Go app: %v\n%s", err, out)
				}
			case typegen.TargetTS:
				pkg, err := typegen.ReadPackageJSON(dir)
				testfiles.OK(t, err)
				if !pkg.Declares("holon-sh") || !pkg.Declares("@modelcontextprotocol/server") || pkg.Declares("zod") {
					t.Errorf("ts package.json = %+v", pkg)
				}
				noPagePkg, err := typegen.ReadPackageJSON(noPageDir)
				testfiles.OK(t, err)
				if noPagePkg.Declares("holon-ui") || noPagePkg.Declares("vite") || noPagePkg.Scripts["build"] != "" || !noPagePkg.Declares("holon-sh") {
					t.Errorf("ts --no-page package.json = %+v", noPagePkg)
				}
				var tsconfig struct {
					CompilerOptions struct {
						Lib []string `json:"lib"`
					} `json:"compilerOptions"`
					Include []string `json:"include"`
				}
				testfiles.OK(t, json.Unmarshal([]byte(testfiles.Read(t, noPageDir, "tsconfig.json")), &tsconfig))
				if slices.Contains(tsconfig.CompilerOptions.Lib, "DOM") || slices.ContainsFunc(tsconfig.Include, func(s string) bool { return strings.HasPrefix(s, "ui/") }) {
					t.Errorf("ts --no-page tsconfig.json = %+v", tsconfig)
				}
				for _, remove := range []string{"server.ts", "vite.config.ts", "ui"} {
					testfiles.OK(t, os.RemoveAll(filepath.Join(dir, remove)))
				}
				testfiles.OK(t, os.Symlink(nodeModules, filepath.Join(dir, "node_modules")))
				testfiles.Write(t, dir, map[string]string{
					"src/helper.ts": "export const answer: number = 42;\n",
					"main.ts":       "import { answer } from \"./src/helper.ts\";\nexport const n: number = answer;\n",
				})
				tscArgs := typegen.CheckArgs(typegen.CheckSpec{Language: "typescript", HasConfig: true})
				if out, err := runCmd(dir, "node", nil, tscArgs); err != nil {
					t.Fatalf("tsc rejected valid .ts import: %v\n%s", err, out)
				}
				testfiles.Write(t, dir, map[string]string{"src/helper.ts": "export const answer: number = \"wrong\";\n"})
				if out, err := runCmd(dir, "node", nil, tscArgs); err == nil {
					t.Fatalf("tsc ignored type error under src/\n%s", out)
				}
			}
			if lang != typegen.TargetTS && (slices.Contains(noPageCreated, "package.json") || slices.Contains(noPageCreated, "tsconfig.json")) {
				t.Errorf("%s --no-page created Node files: %v", lang, noPageCreated)
			}
		})
	}
}

func TestDetectIgnoresProjectManifestOnlyDirectory(t *testing.T) {
	for _, name := range []string{"holon.yaml", "holon.yml"} {
		dir := t.TempDir()
		testfiles.Write(t, dir, map[string]string{name: "origin: acme.holon.tools\n"})
		if langs, existing, err := Detect(dir); err != nil || existing || !slices.Equal(langs, Languages) {
			t.Fatalf("Detect(%s-only) = (%v, %t, %v), want (%v, false, nil)", name, langs, existing, err, Languages)
		}
		testfiles.OK(t, (Project{Dir: dir, Language: "py", Name: "io.github.acme/orders"}).Check())
		testfiles.Write(t, dir, map[string]string{"notes.txt": "keep\n"})
		if langs, existing, err := Detect(dir); err != nil || !existing || len(langs) != 0 {
			t.Fatalf("Detect(%s + notes.txt) = (%v, %t, %v), want ([], true, nil)", name, langs, existing, err)
		}
	}
}
