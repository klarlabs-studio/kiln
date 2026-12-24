//go:build unix

package lock

import (
	"io/fs"
	"syscall"
)

// fileUID is the owner of what info describes.
func fileUID(info fs.FileInfo) (int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}
