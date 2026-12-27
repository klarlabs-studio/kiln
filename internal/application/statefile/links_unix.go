//go:build unix

package statefile

import (
	"io/fs"
	"syscall"
)

// links is how many names info's file has; one where it can't be told.
func links(info fs.FileInfo) uint64 {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 1
	}
	return widen(st.Nlink)
}

// widen takes the link count as each system types it.
func widen[T ~uint16 | ~uint32 | ~uint64](n T) uint64 { return uint64(n) }
