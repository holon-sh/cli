// Package appcheck checks an app's code against its generated clients: its types, and that no function does more than it
// declares. holon check runs it on the developer's machine, and Holon's build and the development pod in their images.
package appcheck

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/tooling/python"
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/holon-sh/protocol/recipe"
)

//go:embed typescript.cjs
var typescript string

// Checker is what checks the types of an app.
type Checker string

const (
	GoVet Checker = "go vet"
	Mypy  Checker = "mypy"
	TSC   Checker = "tsc"
)

// Spec says how to check an app, or without an Entry, the whole project in the directory.
type Spec struct {
	Checker
	Program       string // that runs the checker: go, node or a Python with mypy
	Python        string // of the app, if it is not the Program
	PythonVersion string
	Entry         string
	Cache         string // where mypy keeps what it learned for the next check, if anywhere
}

// InImage checks the app in dir, installed as its recipe says, with the tools of the toolchain images. It uses the
// environment env, or that of this process if env is nil.
func InImage(ctx context.Context, dir string, r recipe.Recipe, cache string, env []string, output io.Writer) error {
	spec := inImage(dir, r)
	spec.Cache = cache
	return Run(ctx, dir, spec, env, output, output)
}

func inImage(dir string, r recipe.Recipe) Spec {
	switch entry := r.Start[len(r.Start)-1]; r.Language {
	case recipe.LanguageNode:
		return Spec{Checker: TSC, Program: "node", Entry: entry}
	case recipe.LanguagePython:
		spec := Spec{Checker: Mypy, Program: "/opt/holon/tools/mypy/bin/python", Python: ".venv/bin/python", Entry: entry}
		if installed, _ := filepath.Glob(filepath.Join(dir, ".venv/lib/python3.*")); len(installed) == 1 {
			spec.PythonVersion = strings.TrimPrefix(filepath.Base(installed[0]), "python")
		}
		return spec
	}
	return Spec{Checker: GoVet, Program: "go"}
}

// Refusal says what is wrong with the app. Any other error is one of the check itself, such as a type checker that was killed.
type Refusal string

func (r Refusal) Error() string { return string(r) }

// Run checks the app in dir: first its types, and then that no function calls what does more than it declares.
func Run(ctx context.Context, dir string, spec Spec, env []string, stdout, stderr io.Writer) error {
	cache := filepath.Join(spec.Cache, spec.PythonVersion) // the reader takes one version's
	if spec.Cache == "" {
		var err error
		if cache, err = os.MkdirTemp("", "holon-check-"); err != nil {
			return err
		}
		defer os.RemoveAll(cache)
	} else if err := forget(dir, filepath.Join(cache, spec.PythonVersion)); err != nil {
		return err
	}
	if err := commandenv.RunStreaming(ctx, dir, spec.Program, arguments(dir, spec, cache), env, stdout, stderr); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.Exited() {
			return Refusal(spec.Checker + " found errors")
		}
		return err
	}
	reader, program := []string{"-e", typescript, "--", "functions"}, spec.Program
	switch spec.Checker {
	case GoVet:
		module, err := loadGoModule(ctx, dir, program, env, stderr)
		if err != nil {
			return err
		}
		return errors.Join(module.checkArguments(stdout), checkEffects(module.functions(), stdout))
	case Mypy:
		// The type checker may run on an older Python, which can't parse the app.
		reader, program = []string{"-P", "-c", python.Functions, cache}, cmp.Or(spec.Python, program)
	}
	var printed bytes.Buffer
	if err := commandenv.RunStreaming(ctx, dir, program, reader, env, &printed, stderr); err != nil {
		return err
	}
	var functions []*function
	if err := json.Unmarshal(printed.Bytes(), &functions); err != nil {
		return err
	}
	return checkEffects(functions, stdout)
}

// forget takes the modules of the app in dir out of a cache of mypy, which keeps the libraries. mypy takes a file for one
// that it has read if it has the same size and time, and says what the names of a module refer to only when it reads it.
func forget(dir, cache string) error {
	return filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == dir {
			return err
		}
		if entry.IsDir() && (strings.HasPrefix(entry.Name(), ".") || slices.Contains([]string{"venv", "node_modules"}, entry.Name())) {
			return fs.SkipDir
		}
		// A module's name has no directories above its root, such as src.
		module, python := strings.CutSuffix(strings.TrimSuffix(strings.TrimPrefix(name, dir+"/"), "i"), ".py") // or .pyi
		for python && module != "" {
			for _, kind := range []string{".meta.ff", ".meta.json", ".refs.json"} {
				if err := os.Remove(filepath.Join(cache, module+kind)); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			_, module, _ = strings.Cut(module, "/")
		}
		return nil
	})
}

// arguments returns the arguments of the type checker, which may write to the directory cache.
func arguments(dir string, spec Spec, cache string) []string {
	switch spec.Checker {
	case GoVet:
		return []string{"vet", "-trimpath", "./..."}
	case Mypy:
		args := []string{"-P", "-m", "mypy", "--python-executable", cmp.Or(spec.Python, spec.Program)}
		if spec.PythonVersion != "" {
			args = append(args, "--python-version", spec.PythonVersion)
		}
		args = append(args, "--export-ref-info", "--no-sqlite-cache", "--cache-dir", cache, "--check-untyped-defs", "--strict-equality", "--explicit-package-bases", "--exclude", `/(\.venv|venv|node_modules)/`)
		if spec.Entry == "" {
			return append(args, ".")
		}
		return append(append(args, spec.Entry), hooks(dir, "python")...)
	}
	args, hooks := []string{"-e", typescript, "--"}, hooks(dir, "node")
	if _, err := os.Stat(filepath.Join(dir, "tsconfig.json")); err != nil && spec.Entry != "" {
		args = append(args, "tsc", "--noEmit", "--strict", "--skipLibCheck", "--allowJs", "--target", "ES2023", "--module", "NodeNext", "--moduleResolution", "NodeNext", "--allowImportingTsExtensions", spec.Entry)
	} else {
		args = append(args, "hooks")
	}
	return append(args, hooks...)
}

// hooks returns the hooks of the app in dir that runtime runs.
func hooks(dir, runtime string) (files []string) {
	found, _ := hookartifact.Discover(os.DirFS(dir))
	for _, hook := range found {
		if hook.Runtime == runtime {
			files = append(files, hook.Path)
		}
	}
	return files
}
