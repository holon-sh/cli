package scaffold

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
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
		{"old mcp server pin", "ts", map[string]string{"package.json": `{"dependencies":{"@modelcontextprotocol/server":"2.4.0"}}`}},
		{"old mcp server range", "ts", map[string]string{"package.json": `{"dependencies":{"@modelcontextprotocol/server":"^2.4.0"}}`}},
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

func TestTypeScriptScaffoldDependencyVersions(t *testing.T) {
	fresh := filepath.Join(t.TempDir(), "fresh")
	project := Project{Dir: fresh, Language: "ts", Name: "com.example/fresh"}
	if err := project.Check(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := project.Write(); err != nil {
		t.Fatal(err)
	}
	if pkg := testfiles.Read(t, fresh, "package.json"); !strings.Contains(pkg, `"@modelcontextprotocol/server": "^2.6.0"`) {
		t.Errorf("package.json missing @modelcontextprotocol/server ^2.6.0:\n%s", pkg)
	}

	for _, spec := range []string{"^2.6.0", ">2.5 <3", ">=2.4.0 ^2.6.0", "2.6 - 2.8", "latest", "*"} {
		existing := filepath.Join(t.TempDir(), "modern")
		testfiles.Write(t, existing, map[string]string{
			"package.json": `{"name":"modern","dependencies":{"@modelcontextprotocol/server":"` + spec + `","holon-sh":"latest"}}`,
		})
		if err := (Project{Dir: existing, Language: "ts", Name: "com.example/modern"}).Check(); err != nil {
			t.Fatalf("Check rejected modern TS dependency spec %q: %v", spec, err)
		}
	}
}
