//go:build !unix

package scaffold

import "os"

func hasDirectoryEntries(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	return len(entries) != 0, err
}
