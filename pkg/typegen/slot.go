package typegen

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/holon-sh/cli/pkg/mcpcontract"
	"github.com/holon-sh/cli/pkg/mcptype"
)

// slots are the project directories each target's generated clients occupy.
var slots = map[string]string{TargetTS: "generated/holon-sh", TargetUI: "generated/holon-ui", TargetPy: "holon/apps", TargetGo: "holon"}

var TypeOnly = []string{
	path.Join(slots[TargetTS], mcptype.TypeScriptDeclarations),
	path.Join(slots[TargetUI], mcptype.TypeScriptDeclarations),
	path.Join(slots[TargetPy], mcptype.PythonOwnTypes),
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
	return filepath.Join(dir, filepath.FromSlash(slots[target]))
}

// slotEntries lists a slot's entries other than Python's bytecode cache.
func slotEntries(directory string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(directory)
	return slices.DeleteFunc(entries, func(entry os.DirEntry) bool { return entry.Name() == "__pycache__" }), err
}

const (
	slashBanner = "// " + mcpcontract.Marker + " app="
	hashBanner  = "# " + mcpcontract.Marker + " app="
)

func scanSlotFile(reader *bufio.Reader, content []byte, unchanged bool) (marked, matches bool) {
	chunk, err := reader.Peek(reader.Size())
	if !bytes.HasPrefix(chunk, []byte(slashBanner)) && !bytes.HasPrefix(chunk, []byte(hashBanner)) {
		return false, false
	}
	// Ownership requires a successful read through EOF, even after the contents differ.
	for {
		if unchanged {
			content, unchanged = bytes.CutPrefix(content, chunk)
		}
		if err != nil {
			marked := err == io.EOF
			return marked, marked && unchanged && len(content) == 0
		}
		_, _ = reader.Discard(len(chunk))
		chunk, err = reader.Peek(reader.Size())
	}
}

func scanSlotEntries(directory string, entries []os.DirEntry, files map[string][]byte) (marked, unchanged bool) {
	unchanged = len(entries) == len(files)
	if len(entries) == 0 {
		return true, unchanged
	}
	reader := bufio.NewReaderSize(nil, 32*1024)
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return false, false
		}
		name := entry.Name()
		file, err := os.Open(filepath.Join(directory, name))
		if err != nil {
			return false, false
		}
		reader.Reset(file)
		content, ok := files[name]
		marked, unchanged = scanSlotFile(reader, content, unchanged && ok)
		_ = file.Close()
		if !marked {
			return false, false
		}
	}
	return true, unchanged
}

// generatedSlot reports whether the project at dir holds a target's generated clients: regular files
// that each carry the generated banner.
func generatedSlot(dir, target string) bool {
	directory := slotDirectory(dir, target)
	entries, err := slotEntries(directory)
	if err != nil || len(entries) == 0 {
		return false
	}
	marked, _ := scanSlotEntries(directory, entries, nil)
	return marked
}

func validateSlot(dir, target string) error {
	_, err := matchSlot(dir, target, nil)
	return err
}

// matchSlot checks ownership and compares a slot's contents in the same pass.
// Only real directories can lead to a writable slot, and Python's holon must stay a namespace package.
func matchSlot(dir, target string, files map[string][]byte) (bool, error) {
	if target == TargetPy {
		for _, name := range []string{"holon.py", filepath.Join("holon", "__init__.py")} {
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				return false, fmt.Errorf("%s shadows the holon namespace package; remove it before generating types", name)
			} else if !errors.Is(err, os.ErrNotExist) {
				return false, err
			}
		}
	}
	path := dir
	for _, name := range strings.Split(slots[target], "/") {
		path = filepath.Join(path, name)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() {
			return false, fmt.Errorf("refusing to write generated clients through %s, which is not a directory", path)
		}
	}
	entries, err := slotEntries(path)
	if err == nil {
		marked, unchanged := scanSlotEntries(path, entries, files)
		if marked {
			return unchanged, nil
		}
	}
	return false, fmt.Errorf("refusing to overwrite unmarked %s", path)
}

func writeSlot(dir, target string, files map[string][]byte) error {
	if unchanged, err := matchSlot(dir, target, files); err != nil || unchanged {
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
		if err := os.WriteFile(filepath.Join(temp, name), content, 0o644); err != nil {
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
