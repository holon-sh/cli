//go:build unix

package scaffold

import (
	"io"
	"os"
	"syscall"
)

func hasDirectoryEntries(dir string) (bool, error) {
	// Require a directory at open time, including when dir names a FIFO.
	file, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false, err
	}
	defer file.Close()

	for {
		entries, err := file.ReadDir(1)
		if err == io.EOF {
			return false, nil
		}
		// ReadDir can return no entries and no error if a child vanished.
		if len(entries) != 0 || err != nil {
			return len(entries) != 0, err
		}
	}
}
