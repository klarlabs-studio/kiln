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
		Mode:  widen(st.Mode),
		Size:  st.Size,
		Mtime: st.Mtim.Nano(),
		Ctime: st.Ctim.Nano(),
		Ino:   st.Ino,
		Dev:   widen(st.Dev),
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

// widen carries a stat field whose type differs by platform (Mode is uint16
// on darwin, uint32 on Linux; Dev int32 and uint64) into the fingerprint.
// The values are compared for equality only, never used as sizes, so a
// sign change on the way is harmless.
func widen[T ~uint16 | ~uint32 | ~int32 | ~uint64](v T) uint64 {
	return uint64(v) //nolint:gosec // compared for equality only
}

// isLink reports a symbolic link.
func (s stat) isLink() bool {
	return s.Mode&unix.S_IFMT == unix.S_IFLNK
}

// isRegular reports a regular file.
func (s stat) isRegular() bool {
	return s.Mode&unix.S_IFMT == unix.S_IFREG
}
