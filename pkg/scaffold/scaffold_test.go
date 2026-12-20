package scaffold

import (
	"os"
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
	if !slices.Contains(created, "server.py") || slices.Contains(created, ".python-version") || !slices.Equal(changed, []string{".gitignore"}) {
		t.Errorf("created %v, changed %v", created, changed)
	}
	if ignore := testfiles.Read(t, dir, ".gitignore"); !strings.HasPrefix(ignore, ".venv\n__pycache__/\n") || !strings.Contains(ignore, "node_modules/") {
		t.Errorf(".gitignore:\n%s", ignore)
	}
	if len(notes) != 1 {
		t.Errorf("notes = %v", notes)
	}
	deps, dev, err := project.NPMPackages("0.0.1-dev.19")
	if err != nil || !slices.Equal(deps, []string{"@modelcontextprotocol/ext-apps@^2.0.4", "holon-ui@latest"}) ||
		!slices.Equal(dev, []string{"@types/node@^26.6.6", "typescript@^7.0.2"}) {
		t.Errorf("NPMPackages = %v, %v, %v", deps, dev, err)
	}
	if _, dev := project.PythonRequirements("0.0.1-dev.19"); !slices.Equal(dev, []string{"holon-types==0.0.1-dev.19"}) {
		t.Errorf("PythonRequirements dev = %v", dev)
	}
	if _, dev := project.PythonRequirements("0.0.1-dev.15+1152a1a"); !slices.Equal(dev, []string{"holon-types"}) {
		t.Errorf("PythonRequirements dev (dirty) = %v", dev)
	}
}

func TestWriteRejectsAnUnsupportedLanguage(t *testing.T) {
	project := Project{Dir: t.TempDir(), Language: "unsupported", Name: "com.example/billing"}
	if _, _, _, err := project.Write(); err == nil {
		t.Fatal("wrote an app for an unsupported language")
	}
	entries, err := os.ReadDir(project.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unsupported language wrote files: %v", entries)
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
