package testfiles

import (
	"os"
	"path/filepath"
	"testing"
)

// OK fails the test if err is not nil.
func OK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Write writes files, keyed by slash-separated paths under root, creating the directories they need.
func Write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		OK(t, os.MkdirAll(filepath.Dir(path), 0o755))
		OK(t, os.WriteFile(path, []byte(content), 0o644))
	}
}

// Read returns the contents of the file at the slash-separated path name under root.
func Read(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	OK(t, err)
	return string(data)
}
