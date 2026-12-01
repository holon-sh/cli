package typegen

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"strings"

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

// installedRuntime verifies that pkg is installed where Node.js resolves it from root.
func installedRuntime(root, pkg string) error {
	for dir := range ancestors(root) {
		if isFile(filepath.Join(dir, "node_modules", pkg, "package.json")) {
			return nil
		}
	}
	return fmt.Errorf("%s is not installed for %s; install it before generating types", pkg, root)
}

// slotDirectory is the directory a target's generated clients occupy in the project at dir.
func slotDirectory(dir, target string) string {
	return filepath.Join(dir, filepath.FromSlash(slots[target].directory))
}

func readSlot(dir, target string) (map[string][]byte, error) {
	directory := slotDirectory(dir, target)
	files := map[string][]byte{}
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir() && entry.Name() == "__pycache__":
			return fs.SkipDir
		case entry.IsDir():
			return nil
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

// generatedSlot reports whether the project at dir holds a target's generated clients and nothing else there.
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
	if err != nil {
		return err
	}
	if maps.EqualFunc(written, files, bytes.Equal) {
		return nil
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
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, content, 0o644); err != nil {
			return err
		}
	}
	backup, err := os.MkdirTemp(parent, generatedTemp)
	if err != nil {
		return err
	}
	if err = os.Remove(backup); err != nil {
		return err
	}
	moved := false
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
