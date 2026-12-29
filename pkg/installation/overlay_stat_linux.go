//go:build linux

package installation

import (
	"io/fs"
	"syscall"
	"time"
)

func fileIdentity(info fs.FileInfo) (dev, ino uint64, ctime time.Time, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, time.Time{}, false
	}
	return uint64(st.Dev), st.Ino, time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec)), true
}
