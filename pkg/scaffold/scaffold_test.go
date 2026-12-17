package scaffold

import (
	"context"
	"net/http"
	"net/http/httptest"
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

func TestResolve(t *testing.T) {
	bodies := map[string]string{
		"/holon-ui/latest":       `{"version": "0.0.1-dev.11"}`,
		"/holon-sh/latest":       `{"version": "0.0.1-dev.6"}`,
		"/pypi/holon-sh/json":    `{"info": {"version": "0.0.1.dev5"}}`,
		"/pypi/holon-types/json": `{"info": {"version": "0.0.1.dev20"}}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := bodies[r.URL.Path]; ok {
			_, _ = w.Write([]byte(body))
		} else {
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	local := registries{npm: server.URL, pypi: server.URL}

	for _, cli := range []string{"0.0.1-dev.15+1152a1a", "dev"} {
		versions, err := local.resolve(context.Background(), "py", cli)
		if err != nil {
			t.Fatal(err)
		}
		if want := (Versions{UI: "0.0.1-dev.11", SDK: "0.0.1.dev5", CLI: "0.0.1.dev20"}); versions != want {
			t.Errorf("py versions from holon %s = %+v, want %+v", cli, versions, want)
		}
	}
	versions, err := local.resolve(context.Background(), "ts", "0.0.1-dev.19")
	if want := (Versions{UI: "0.0.1-dev.11", SDK: "0.0.1-dev.6", CLI: "0.0.1-dev.19"}); err != nil || versions != want {
		t.Errorf("ts versions = %+v, %v, want %+v", versions, err, want)
	}
	if _, err := (registries{npm: server.URL + "/missing", pypi: server.URL}).resolve(context.Background(), "py", "0.0.1-dev.19"); err == nil {
		t.Error("resolve from a failing registry succeeded")
	}
}
