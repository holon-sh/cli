package appcheck

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
