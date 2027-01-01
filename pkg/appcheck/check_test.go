package appcheck

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol/recipe"
)

func TestInImage(t *testing.T) {
	project := func(files ...string) map[string]string {
		of := map[string]string{"package.json": "{}"}
		for _, name := range files {
			of[name] = "{}"
		}
		return of
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string // the end of the command, which has what depends on the app
	}{
		{"Python in an environment that is a link", map[string]string{"pyproject.toml": "[project]\nname = \"a\"\n", "uv.lock": "version = 1\n", "src/server.py": "", "hooks/pre-deploy.py": ""}, " src/server.py hooks/pre-deploy.py"},
		{"TypeScript as its project says", project("server.ts", "tsconfig.json"), " -- hooks"},
		{"TypeScript with its hooks", project("server.ts", "tsconfig.json", "hooks/pre-deploy.ts"), " -- hooks hooks/pre-deploy.ts"},
		{"TypeScript without a project", project("server.ts", "hooks/pre-deploy.ts"), " --allowImportingTsExtensions server.ts hooks/pre-deploy.ts"},
		{"Go", map[string]string{"go.mod": "module a\n", "server.go": "package main\n"}, "go vet -trimpath ./..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, environment := t.TempDir(), t.TempDir()
			testfiles.Write(t, dir, tc.files)
			testfiles.Write(t, environment, map[string]string{"lib/python3.13/site-packages/a.py": ""})
			testfiles.OK(t, os.Symlink(environment, filepath.Join(dir, ".venv")))
			r, err := recipe.Read(os.DirFS(dir), "", recipe.Development)
			testfiles.OK(t, err)
			spec := inImage(dir, r)
			command := strings.Join(append([]string{spec.Program}, arguments(dir, spec, "cache")...), " ")
			if !strings.HasSuffix(command, tc.want) || spec.Checker == Mypy && !strings.Contains(command, " --python-version 3.13 ") {
				t.Fatalf("%s, want %s", command, tc.want)
			}
		})
	}
}

func TestRunKeepsNothingOfTheAppInItsCache(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil || exec.Command(python, "-m", "mypy", "--version").Run() != nil {
		t.Skip("mypy is not installed")
	}
	dir, cache := t.TempDir(), t.TempDir()
	const uses, helper, stub = "from helper import helper\n\nx: int = helper()\n", "def helper() -> int:\n    a = 1\n    return a\n", "def helper() -> int: ...\n"
	for _, tc := range []struct {
		name, version, server, helper, stub string
		wrong                               bool
	}{
		{"right", "3.14", uses, helper, "", false},
		{"wrong, and as long", "3.14", uses, strings.ReplaceAll(helper, "int", "str"), "", true},
		{"right again", "3.14", uses, helper, "", false},
		{"a file that it no longer imports", "3.14", "x = 1\n", "def (", "", false},
		{"another version", "3.13", uses, helper, "", false},
		{"a stub", "3.13", uses, "", stub, false},
		{"a wrong stub, as long", "3.13", uses, "", strings.ReplaceAll(stub, "int", "str"), true},
	} {
		for name, text := range map[string]string{"server.py": tc.server, "helper.py": tc.helper, "helper.pyi": tc.stub} {
			_ = os.Remove(filepath.Join(dir, name))
			if text != "" {
				testfiles.Write(t, dir, map[string]string{name: text})
				testfiles.OK(t, os.Chtimes(filepath.Join(dir, name), time.Unix(1, 0), time.Unix(1, 0)))
			}
		}
		var out strings.Builder
		err := Run(t.Context(), dir, Spec{Checker: Mypy, Program: python, Args: []string{"-m", "mypy"}, Python: python, PythonVersion: tc.version, Entry: "server.py", Cache: cache}, nil, &out, &out)
		if want := map[bool]string{false: "<nil>", true: "mypy: exit status 1"}[tc.wrong]; fmt.Sprint(err) != want {
			t.Errorf("%s: %v, want %s\n%s", tc.name, err, want, &out)
		}
	}
}
