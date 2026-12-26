//go:build unix

package gocache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

var (
	// errLocked reports a base another box is trimming.
	errLocked = errors.New("gocache: the base is being trimmed")
	// errNotRegular reports a stamp or lock that is not a regular file:
	// something an untrusted run of the same user may have planted.
	errNotRegular = errors.New("not a regular file")
)

// openPlain opens a file in the base without following a link and without
// blocking on a named pipe, and keeps it only when it is a regular file.
func openPlain(path string, flag int) (*os.File, error) {
	f, err := os.OpenFile(path, flag|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: a link", errNotRegular)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s", errNotRegular, info.Mode().Type())
	}
	return f, nil
}

// lockBase takes the base's trim lock without waiting.
func lockBase(base string) (func(), error) {
	f, err := openPlain(filepath.Join(base, lockFile), os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}

// FreeSpace is the space available to an unprivileged user on the volume
// holding path.
func FreeSpace(path string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil //nolint:gosec,unconvert // the field types differ by platform
}

// readStamp is when the last base pass ran.
func readStamp(base string) (time.Time, error) {
	f, err := openPlain(filepath.Join(base, stampFile), os.O_RDONLY)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

// writeStamp records a pass: a new file renamed over whatever is at the
// stamp, so a link or a pipe there is replaced, never written through.
func writeStamp(base string, at time.Time) error {
	f, err := os.CreateTemp(base, stampFile+"-*")
	if err != nil {
		return err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chtimes(name, at, at); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, filepath.Join(base, stampFile)); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}
