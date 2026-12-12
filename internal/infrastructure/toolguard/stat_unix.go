//go:build unix

package toolguard

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// lstat reads what the kernel keeps about path, without following a final
// symlink. ok is false when path does not exist.
//
// The change time is the one field here the box user cannot set: touch and
// utimes rewrite mtime, not ctime, and every write, chmod, rename or link
// moves it. With the inode, a replaced or rewritten binary cannot come back
// with the fingerprint it had.
func lstat(path string) (stat, bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return stat{}, false, nil
		}
		return stat{}, false, &fs.PathError{Op: "lstat", Path: path, Err: err}
	}
	return stat{
		Mode:  uint32(st.Mode),
		Size:  st.Size,
		Mtime: st.Mtim.Nano(),
		Ctime: st.Ctim.Nano(),
		Ino:   st.Ino,
		Dev:   uint64(st.Dev), //nolint:gosec // a device number, compared, never used as a size
	}, true, nil
}

// mine reports that the box user can change path: it owns it (and so may
// chmod it writable), or may write it as it stands. ok is false when path
// does not exist.
func mine(path string) (yes, ok bool) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return false, false
	}
	if int(st.Uid) == os.Getuid() {
		return true, true
	}
	return unix.Access(path, unix.W_OK) == nil, true
}
