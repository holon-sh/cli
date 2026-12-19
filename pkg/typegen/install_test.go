package typegen

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestGenerateInstallsADeclaredRuntime(t *testing.T) {
	t.Setenv("VIRTUAL_ENV", "")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	stand := func(commands []string, first, last string) {
		for i, command := range commands {
			script := "#!/bin/sh\n"
			if i == 0 {
				script += first + "\n"
			}
			if i == len(commands)-1 {
				script += last + "\n"
			}
			put(t, bin, command, script)
			if err := os.Chmod(filepath.Join(bin, command), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	c, extract := checkoutConsumer(t, TargetTS)
	python, page, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{python, page, elsewhere} {
		put(t, dir, "pyproject.toml", "[project]\nname = \"app\"\nversion = \"1\"\nrequires-python = \">=3.12\"\ndependencies = [\"holon-sh\"]\n")
		put(t, dir, "uv.lock", "version = 1\nrequires-python = \">=3.12\"\n")
	}
	put(t, page, "package.json", `{"packageManager":"pnpm@11.25.0","dependencies":{"holon-ui":"^0.0.1"}}`)
	put(t, page, ".venv/.gitignore", "*")
	if err := os.MkdirAll(filepath.Join(page, ".venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/env", filepath.Join(page, ".venv", "bin", "python")); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		installed string
		commands  []string
		consumer  Consumer
	}{
		{"node_modules/holon-sh/package.json", []string{"npm"}, c},
		{".venv/bin/python", []string{"uv"}, Consumer{Name: "app", Dir: python, Targets: []string{TargetPy}}},
		{"node_modules/holon-ui/package.json", []string{"uv", "pnpm"}, Consumer{Name: "page", Dir: page, Targets: []string{TargetUI}}},
	} {
		stand(test.commands, "mkdir -p "+filepath.Dir(test.installed), "touch "+test.installed)
		var output bytes.Buffer
		if err := Generate(t.Context(), []Consumer{test.consumer}, Options{Stdout: &output, Stderr: &output, Run: extract}); err != nil {
			t.Fatalf("%s: generate: %v\n%s", test.installed, err, &output)
		}
		if _, err := os.Stat(filepath.Join(test.consumer.Dir, test.installed)); err != nil {
			t.Fatalf("%s was not installed: %v", test.installed, err)
		}
		stand(test.commands, "exit 17", "exit 17")
		if err := Generate(t.Context(), []Consumer{test.consumer}, Options{Run: extract}); err != nil {
			t.Fatalf("%s: installed runtime was reinstalled: %v", test.installed, err)
		}
	}
	stand([]string{"uv"}, "", "")
	if err := Generate(t.Context(), []Consumer{{Name: "app", Dir: elsewhere, Targets: []string{TargetPy}}}, Options{Run: extract}); err != nil {
		t.Fatalf("an environment kept outside the project: %v", err)
	}
}
