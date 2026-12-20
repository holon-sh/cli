package typegen

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/internal/flong"
)

// slots are the project directories each target's generated clients occupy.
var slots = map[string]struct {
	directory, comment string
	language           flong.Target
}{
	TargetTS: {"generated/holon-sh", "//", flong.TargetTypeScript},
	TargetUI: {"generated/holon-ui", "//", flong.TargetTypeScript},
	TargetPy: {"holon/apps", "#", flong.TargetPython},
	TargetGo: {"holon", "//", flong.TargetGo},
}

var TypeOnly = []string{
	slots[TargetTS].directory + "/**/" + typeScriptDeclarations,
	slots[TargetUI].directory + "/**/" + typeScriptDeclarations,
}

// generatedTemp prefixes the directories a slot is written through, which sources leave out.
const generatedTemp = ".holon-generated-"

// ancestors yields dir and each directory above it, up to the filesystem root.
func ancestors(dir string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for yield(dir) && filepath.Dir(dir) != dir {
			dir = filepath.Dir(dir)
		}
	}
}

func findFileUp(dir string, rel ...string) string {
	for current := range ancestors(dir) {
		if path := filepath.Join(append([]string{current}, rel...)...); clientutil.IsFile(path) {
			return path
		}
	}
	return ""
}

// installedRuntime verifies that pkg is installed where Node.js resolves it from root.
func installedRuntime(root, pkg string) error {
	if findFileUp(root, "node_modules", pkg, "package.json") == "" {
		return fmt.Errorf("%s is not installed for %s; install it before generating types", pkg, root)
	}
	return nil
}

func slotDirectory(dir, target string) string {
	return filepath.Join(dir, filepath.FromSlash(slots[target].directory))
}

func readSlot(dir, target string) (map[string][]byte, error) {
	directory, files := slotDirectory(dir, target), map[string][]byte{}
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			if err == nil && entry.Name() == "__pycache__" {
				return fs.SkipDir
			}
			return err
		}
		var text []byte
		if entry.Type().IsRegular() {
			if text, err = os.ReadFile(path); err != nil {
				return err
			}
		}
		line, _, _ := bytes.Cut(text, []byte("\n"))
		if by, ok := strings.CutPrefix(string(line), slots[target].comment+" "); !ok || by != header && by != flongHeader {
			return fmt.Errorf("refusing to overwrite %s, which has no generated-code header; move or delete it", path)
		}
		name, _ := filepath.Rel(directory, path)
		files[filepath.ToSlash(name)] = text
		return nil
	})
	return files, err
}

func generatedSlot(dir, target string) bool {
	files, err := readSlot(dir, target)
	return err == nil && len(files) != 0
}

// validateSlot accepts a target's slot in the project at dir when it is absent, empty or generated,
// and reached through real directories rather than symlinks that could lead out of the project.
// Python's holon must also stay a namespace package.
func validateSlot(dir, target string) (map[string][]byte, error) {
	if target == TargetPy {
		for _, name := range []string{"holon.py", filepath.Join("holon", "__init__.py")} {
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				return nil, fmt.Errorf("%s shadows the holon namespace package; remove it before generating types", name)
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	path := dir
	for _, name := range strings.Split(slots[target].directory, "/") {
		path = filepath.Join(path, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("refusing to write generated clients through %s, which is not a directory", path)
		}
	}
	return readSlot(dir, target)
}

func writeSlot(dir, target string, files map[string][]byte) error {
	written, err := validateSlot(dir, target)
	if err != nil || maps.EqualFunc(written, files, bytes.Equal) {
		return err
	}
	directory := slotDirectory(dir, target)
	parent := filepath.Dir(directory)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(parent, generatedTemp)
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err := os.Chmod(temp, 0o755); err != nil {
		return err
	}
	for name, content := range files {
		file := filepath.Join(temp, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, content, 0o644)); err != nil {
			return err
		}
	}
	backup, moved := filepath.Join(parent, generatedTemp+rand.Text()), false
	if err = os.Rename(directory, backup); err == nil {
		moved = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = os.Rename(temp, directory); err != nil {
		if moved {
			err = errors.Join(err, os.Rename(backup, directory))
		}
		return err
	}
	return os.RemoveAll(backup)
}

// CheckFlags returns the compiler flags for type-checking language; entry is checked directly when
// TypeScript has no tsconfig.json (or always for mypy when non-empty).
func CheckFlags(language, entry string, hasConfig bool, devNull string) ([]string, error) {
	if language == "python" {
		return []string{"-m", "mypy", "--no-incremental", "--cache-dir", devNull, "--check-untyped-defs", "--explicit-package-bases", "--exclude", `/(\.venv|venv|node_modules)/`, cmp.Or(entry, ".")}, nil
	}
	if hasConfig {
		return []string{"--noEmit"}, nil
	}
	if entry == "" {
		return nil, fmt.Errorf("no tsconfig.json here or in a parent directory; checking a project needs one")
	}
	return []string{"--noEmit", "--strict", "--skipLibCheck", "--allowJs", "--target", "ES2023", "--module", "NodeNext", "--moduleResolution", "NodeNext", "--allowImportingTsExtensions", entry}, nil
}

func Check(ctx context.Context, c Consumer, options Options) error {
	o, dir := options.defaults(), c.Dir
	var languages []string
	for _, target := range c.Targets {
		language := slots[target].language
		if language == "" || language == flong.TargetGo {
			continue
		}
		if pkg, ok := NodePackages[target]; ok {
			if err := installedRuntime(dir, pkg); err != nil {
				return err
			}
		}
		if !generatedSlot(dir, target) {
			return fmt.Errorf("%s has no generated clients; run holon types generate", slotDirectory(dir, target))
		}
		languages = append(languages, string(language))
	}
	if len(languages) == 0 {
		return fmt.Errorf("%s: Go clients are generated; run go test ./... to check the project", dir)
	}
	slices.Sort(languages)
	for _, language := range slices.Compact(languages) {
		if err := checkLanguage(ctx, dir, "", language, o); err != nil {
			return fmt.Errorf("%s does not type-check against its typed contracts: %w", filepath.Base(dir), err)
		}
	}
	fmt.Fprintf(o.Stdout, "%s: typed contracts check passed.\n", filepath.Base(dir))
	return nil
}

func checkLanguage(ctx context.Context, dir, entry, language string, o Options) error {
	args, err := CheckFlags(language, entry, language != "python" && findFileUp(dir, "tsconfig.json") != "", os.DevNull)
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	program := ""
	if language == "python" {
		program = pythonEnvironment(dir)
	} else {
		manifest := findFileUp(dir, "node_modules", "typescript", "package.json")
		if manifest == "" {
			return fmt.Errorf("typescript is not installed for %s", dir)
		}
		var pkg struct{ Bin map[string]string }
		if data, err := os.ReadFile(manifest); err != nil || json.Unmarshal(data, &pkg) != nil || pkg.Bin["tsc"] == "" {
			return fmt.Errorf("%s: missing bin.tsc", manifest)
		}
		args = append([]string{filepath.Join(filepath.Dir(manifest), pkg.Bin["tsc"])}, args...)
	}
	if program == "" {
		if program, err = typeLanguages[language].localProgram(ctx); err != nil {
			return err
		}
	}
	return commandenv.RunStreaming(ctx, dir, program, args, append(commandenv.Environ(o.Env), "PYTHONDONTWRITEBYTECODE=1"), o.Stdout, o.Stderr)
}

// CheckEntry is the consumer's own server entry, relative to the consumer directory, and its language, for a
// type check against the dependencies installed in its image. It reports false for consumers without an
// extracted server.
func (p *Prepared) CheckEntry(consumer string) (entry, language string, ok bool) {
	c := p.consumer(consumer)
	if c == nil || c.server == nil || c.server.metadata.Schema == nil {
		return "", "", false
	}
	entry, _ = filepath.Rel(c.Dir, filepath.Join(c.server.origin, c.server.entry))
	return filepath.ToSlash(entry), c.server.language(), true
}

func pythonEnvironment(dir string) string {
	for _, venv := range []string{".venv", "venv"} {
		if python := findFileUp(dir, venv, "bin", "python"); python != "" {
			return python
		}
	}
	if active := os.Getenv("VIRTUAL_ENV"); active != "" && clientutil.IsFile(filepath.Join(active, "bin", "python")) {
		return filepath.Join(active, "bin", "python")
	}
	return ""
}
