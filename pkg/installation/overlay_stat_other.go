//go:build !darwin && !linux

package installation

import (
	"io/fs"
	"time"
)

func fileIdentity(fs.FileInfo) (uint64, uint64, time.Time, bool) { return 0, 0, time.Time{}, false }
