//go:build !unix

package toolguard

import (
	"errors"
	"io/fs"
	"os"
)

// lstat is the portable fallback: no change time or inode, so a rewrite
// that restores size and mtime is not seen. kiln ships for Linux and macOS.
func lstat(path string) (stat, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return stat{}, false, nil
	}
	if err != nil {
		return stat{}, false, err
	}
	return stat{Mode: uint64(info.Mode()), Size: info.Size(), Mtime: info.ModTime().UnixNano()}, true, nil
}

// mine treats every existing path as the box user's: without ownership to
// read, watching too much is the safe side.
func mine(path string) (yes, ok bool) {
	if _, err := os.Lstat(path); err != nil {
		return false, false
	}
	return true, true
}

// isLink reports a symbolic link.
func (s stat) isLink() bool {
	return fs.FileMode(s.Mode)&fs.ModeSymlink != 0
}

// isRegular reports a regular file.
func (s stat) isRegular() bool {
	return fs.FileMode(s.Mode).IsRegular()
}
