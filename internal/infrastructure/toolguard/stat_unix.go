//go:build unix

package toolguard

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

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

// errNotRegular: what is at a path the guard would read as a binary is a
// FIFO, a device, a directory or a link.
var errNotRegular = errors.New("not a regular file")

// openBinary opens path to read it as a binary: without following a final
// link (the caller passes a path with every link resolved) and without
// blocking, so a FIFO swapped in cannot hang the guard. It refuses anything
// but a regular file and returns the descriptor's own stat, which pins the
// file whatever later happens to the path.
func openBinary(path string) (*os.File, stat, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, stat{}, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := fstat(f)
	if err != nil {
		_ = f.Close()
		return nil, stat{}, err
	}
	if !st.isRegular() {
		_ = f.Close()
		return nil, stat{}, &fs.PathError{Op: "open", Path: path, Err: errNotRegular}
	}
	return f, st, nil
}

// fstat reads what the kernel keeps about an open file, as lstat does for
// a path.
func fstat(f *os.File) (stat, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil { //nolint:gosec // a descriptor fits an int
		return stat{}, &fs.PathError{Op: "fstat", Path: f.Name(), Err: err}
	}
	return stat{
		Mode:  widen(st.Mode),
		Size:  st.Size,
		Mtime: st.Mtim.Nano(),
		Ctime: st.Ctim.Nano(),
		Ino:   st.Ino,
		Dev:   widen(st.Dev),
	}, nil
}

// lockRecord takes an exclusive lock beside a record, for a check that
// reads it, changes it and writes it back while other boxes do the same.
// It waits at most lockWait, and refuses after: the lock file is in a
// directory the box user, and so an untrusted run, can write.
func lockRecord(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // kiln's own state
	if err != nil {
		return nil, fmt.Errorf("toolguard: %w", err)
	}
	deadline := time.Now().Add(lockWait)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) //nolint:gosec // a descriptor fits an int
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(deadline) {
			_ = f.Close()
			return nil, fmt.Errorf("toolguard: lock %s: held by another process for over %s: %w", path, lockWait, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN) //nolint:gosec // a descriptor fits an int
		_ = f.Close()
	}, nil
}
