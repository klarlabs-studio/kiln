//go:build unix

package statefile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// openDirs opens base as given, then each of dirs below it without
// following a link. create makes a missing one first.
func openDirs(base string, dirs []string, create bool) (int, error) {
	fd, err := unix.Open(base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, &fs.PathError{Op: "open", Path: base, Err: err}
	}
	for _, d := range dirs {
		if err := plainName(d); err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
		next, err := unix.Openat(fd, d, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) && create {
			if err = unix.Mkdirat(fd, d, 0o750); err == nil || errors.Is(err, unix.EEXIST) {
				next, err = unix.Openat(fd, d, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			}
		}
		_ = unix.Close(fd)
		if err != nil {
			return -1, entryErr(d, err)
		}
		fd = next
	}
	return fd, nil
}

// entryErr names what was refused: a link or a wrong kind of entry is
// ErrNotStateFile, anything else stays what it is.
func entryErr(name string, err error) error {
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.EMLINK) {
		return fmt.Errorf("%s: %w", name, ErrNotStateFile)
	}
	return &fs.PathError{Op: "open", Path: name, Err: err}
}

func read(base string, dirs []string, name string, limit int64) ([]byte, error) {
	if err := plainName(name); err != nil {
		return nil, err
	}
	dfd, err := openDirs(base, dirs, false)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	_ = unix.Close(dfd)
	if err != nil {
		return nil, entryErr(name, err)
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("%s: %w", name, ErrNotStateFile)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s: %w", name, ErrNotStateFile)
	}
	return data, nil
}

func write(base string, dirs []string, name string, data []byte, perm fs.FileMode) error {
	if err := plainName(name); err != nil {
		return err
	}
	dfd, err := openDirs(base, dirs, true)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dfd) }()
	var salt [8]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return err
	}
	tmp := "." + name + "-" + hex.EncodeToString(salt[:])
	fd, err := unix.Openat(dfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(perm.Perm()))
	if err != nil {
		return entryErr(tmp, err)
	}
	// After the rename the name is gone and this is a no-op; on any early
	// return it removes the debris.
	defer func() { _ = unix.Unlinkat(dfd, tmp, 0) }()
	f := os.NewFile(uintptr(fd), tmp)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	// fsync before rename: a rename orders, it does not make durable.
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	// The umask may have narrowed perm at the open; a state file has
	// exactly perm.
	if err := f.Chmod(perm.Perm()); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// The rename replaces a link at name; it never writes through one.
	return unix.Renameat(dfd, tmp, dfd, name)
}

func remove(base string, dirs []string, name string) error {
	if err := plainName(name); err != nil {
		return err
	}
	dfd, err := openDirs(base, dirs, false)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dfd) }()
	if err := unix.Unlinkat(dfd, name, 0); err != nil {
		return &fs.PathError{Op: "remove", Path: name, Err: err}
	}
	return nil
}
