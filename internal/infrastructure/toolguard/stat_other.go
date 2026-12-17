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

var errNotRegular = errors.New("not a regular file")

// openBinary is the portable fallback: it refuses what lstat does not show
// as a regular file. kiln ships for Linux and macOS, where stat_unix opens
// without following or blocking.
func openBinary(path string) (*os.File, stat, error) {
	st, ok, err := lstat(path)
	if err != nil {
		return nil, stat{}, err
	}
	if !ok || !st.isRegular() {
		return nil, stat{}, &fs.PathError{Op: "open", Path: path, Err: errNotRegular}
	}
	f, err := os.Open(path) //nolint:gosec // a recorded PATH entry, read not executed
	if err != nil {
		return nil, stat{}, err
	}
	st, err = fstat(f)
	if err != nil {
		_ = f.Close()
		return nil, stat{}, err
	}
	return f, st, nil
}

func fstat(f *os.File) (stat, error) {
	info, err := f.Stat()
	if err != nil {
		return stat{}, err
	}
	return stat{Mode: uint64(info.Mode()), Size: info.Size(), Mtime: info.ModTime().UnixNano()}, nil
}

// lockRecord is a no-op without flock; kiln ships for Linux and macOS.
func lockRecord(string) (func(), error) { return func() {}, nil }
