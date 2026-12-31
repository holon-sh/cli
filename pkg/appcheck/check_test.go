package appcheck

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol/recipe"
)

func TestInImage(t *testing.T) {
	const python = "/opt/holon/tools/mypy/bin/python"
	for _, tc := range []struct {
		name    string
		files   map[string]string
		program string
		want    []string // arguments in a row
		not     string
	}{
		{"Python in an environment that is a link", map[string]string{"pyproject.toml": "[project]\nname = \"a\"\n", "uv.lock": "version = 1\n", "src/server.py": "", "hooks/pre-deploy.py": ""}, python, []string{"src/server.py", "hooks/pre-deploy.py"}, ""},
		{"TypeScript as its project says", map[string]string{"package.json": "{}", "server.ts": "", "tsconfig.json": "{}"}, "node", []string{"--", "tsc", "--noEmit"}, "server.ts"},
		{"TypeScript with its hooks", map[string]string{"package.json": "{}", "server.ts": "", "tsconfig.json": "{}", "hooks/pre-deploy.ts": ""}, "node", []string{"--", "hooks", "hooks/pre-deploy.ts"}, "server.ts"},
		{"TypeScript without a project", map[string]string{"package.json": "{}", "server.ts": "", "hooks/pre-deploy.ts": ""}, "node", []string{"server.ts", "hooks/pre-deploy.ts"}, "hooks"},
		{"Go", map[string]string{"go.mod": "module a\n", "server.go": "package main\n"}, "go", []string{"vet", "-trimpath", "./..."}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, environment := t.TempDir(), t.TempDir()
			testfiles.Write(t, dir, tc.files)
			testfiles.Write(t, environment, map[string]string{"lib/python3.13/site-packages/a.py": ""})
			testfiles.OK(t, os.Symlink(environment, filepath.Join(dir, ".venv")))
			r, err := recipe.Read(os.DirFS(dir), recipe.Development)
			testfiles.OK(t, err)
			program, spec := inImage(dir, r)
			args := arguments(dir, spec, "cache")
			if program != tc.program || !strings.Contains(strings.Join(args, "\n")+"\n", strings.Join(tc.want, "\n")+"\n") || tc.not != "" && slices.Contains(args, tc.not) {
				t.Fatalf("%s %q, want %s with %q and without %q", program, args, tc.program, tc.want, tc.not)
			}
			if version := slices.Index(args, "--python-version"); program == python && (version < 0 || args[version+1] != "3.13") {
				t.Fatalf("%q, want the Python version of the app's environment", args)
			}
		})
	}
}

func TestRunKeepsNothingOfTheAppInItsCache(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil || exec.Command(python, "-m", "mypy", "--version").Run() != nil {
		t.Skip("mypy is not installed")
	}
	version, err := exec.Command(python, "-c", "import sys; print('%d.%d' % sys.version_info[:2])").Output()
	testfiles.OK(t, err)
	dir, cache := t.TempDir(), t.TempDir()
	check := func(version, server, helper string) error {
		testfiles.Write(t, dir, map[string]string{"server.py": server, "helper.py": helper})
		var out strings.Builder
		spec := Spec{Language: "python", Entry: "server.py", PythonExecutable: python, PythonVersion: version, Cache: cache}
		err := Run(t.Context(), dir, python, spec, nil, &out, &out)
		if err != nil {
			err = fmt.Errorf("%w: %s", err, &out)
		}
		return err
	}
	current := strings.TrimSpace(string(version))
	const uses, helper = "from helper import helper\n\nx: int = helper()\n", "def helper() -> int:\n    a = 1\n    return a\n"
	testfiles.OK(t, check(current, uses, helper))
	if err, refused := check(current, uses, strings.ReplaceAll(helper, "int", "str")), Refusal(""); !errors.As(err, &refused) || refused != "mypy found errors" {
		t.Fatalf("check = %v, want a refusal", err)
	}
	testfiles.OK(t, check(current, uses, helper))
	testfiles.OK(t, check(current, "x = 1\n", "def ("))
	testfiles.OK(t, check("3.13", uses, helper))

	stub := filepath.Join(dir, "helper.pyi")
	testfiles.OK(t, os.Remove(filepath.Join(dir, "helper.py")))
	for _, tc := range []struct{ returns, want string }{{"int", ""}, {"str", "mypy found errors"}} {
		testfiles.Write(t, dir, map[string]string{"helper.pyi": "def helper() -> " + tc.returns + ": ...\n"})
		testfiles.OK(t, os.Chtimes(stub, time.Unix(1, 0), time.Unix(1, 0)))
		err := Run(t.Context(), dir, python, Spec{Language: "python", Entry: "server.py", PythonExecutable: python, PythonVersion: "3.13", Cache: cache}, nil, io.Discard, io.Discard)
		if (err == nil) != (tc.want == "") || err != nil && err.Error() != tc.want {
			t.Fatalf("a stub that returns %s: %v, want %q", tc.returns, err, tc.want)
		}
	}
}

func TestRunTellsAKilledCheckerFromARefusal(t *testing.T) {
	bin, app := t.TempDir(), t.TempDir()
	testfiles.Write(t, bin, map[string]string{"go": "#!/bin/sh\nkill -9 $$\n"})
	testfiles.OK(t, os.Chmod(filepath.Join(bin, "go"), 0o755))
	testfiles.Write(t, app, map[string]string{
		"package.json":                         "{}",
		"node_modules/typescript/package.json": `{"name":"typescript","bin":{"tsc":"tsc.js"}}`,
		"node_modules/typescript/tsc.js":       `process.kill(process.pid, "SIGKILL"); setTimeout(() => {}, 1e4);`,
	})
	for language, program := range map[string]string{"go": filepath.Join(bin, "go"), "typescript": "node"} {
		err := Run(t.Context(), app, program, Spec{Language: language}, nil, io.Discard, io.Discard)
		if _, refused := errors.AsType[Refusal](err); err == nil || refused {
			t.Errorf("%s: check = %v, want an error that is no refusal", language, err)
		}
	}
}
