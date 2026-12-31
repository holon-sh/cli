package scaffold

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/appcheck"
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
		files          map[string]string
	}{
		{"start script", "ts", map[string]string{"package.json": `{"scripts": {"start": "node app.js"}}`}},
		{"poetry", "py", map[string]string{"pyproject.toml": "", "poetry.lock": ""}},
		{"server entry", "py", map[string]string{"pyproject.toml": "", "src/server.py": "import mcp"}},
		{"no manifest", "py", map[string]string{"package.json": "{}"}},
		{"go package", "go", map[string]string{"go.mod": "module m\n", "main.go": "package main"}},
	} {
		dir := t.TempDir()
		testfiles.Write(t, dir, tc.files)
		if err := (Project{Dir: dir, Language: tc.language, Name: "com.example/a"}).Check(); err == nil {
			t.Errorf("%s: Check accepted the project", tc.name)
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
	for _, lang := range Languages {
		t.Run(lang, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "orders")
			created, _, _, err := (Project{Dir: dir, Language: lang, Name: "io.github.acme/orders"}).Write()
			testfiles.OK(t, err)
			if server := testfiles.Read(t, dir, "server."+lang); slices.Contains(created, "server.json") || !strings.Contains(server, `"io.github.acme/orders"`) || !strings.Contains(server, `"The orders app"`) {
				t.Fatalf("created %v with server:\n%s", created, server)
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
				if pkg := testfiles.Read(t, dir, "package.json"); !strings.Contains(pkg, `"holon-sh"`) || !strings.Contains(pkg, `"@modelcontextprotocol/server"`) || strings.Contains(pkg, `"zod"`) {
					t.Errorf("ts package.json:\n%s", pkg)
				}
				for _, remove := range []string{"server.ts", "vite.config.ts", "ui"} {
					testfiles.OK(t, os.RemoveAll(filepath.Join(dir, remove)))
				}
				testfiles.OK(t, os.Symlink(nodeModules, filepath.Join(dir, "node_modules")))
				testfiles.Write(t, dir, map[string]string{
					"src/helper.ts": "export const answer: number = 42;\n",
					"main.ts":       "import { answer } from \"./src/helper.ts\";\nexport const n: number = answer;\n",
				})
				tsc := func() (string, error) {
					var out bytes.Buffer
					err := appcheck.Run(t.Context(), dir, appcheck.Spec{Checker: appcheck.TSC, Program: "node"}, nil, &out, &out)
					return out.String(), err
				}
				if out, err := tsc(); err != nil {
					t.Fatalf("tsc rejected valid .ts import: %v\n%s", err, out)
				}
				testfiles.Write(t, dir, map[string]string{"src/helper.ts": "export const answer: number = \"wrong\";\n"})
				if out, err := tsc(); err == nil {
					t.Fatalf("tsc ignored type error under src/\n%s", out)
				}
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
