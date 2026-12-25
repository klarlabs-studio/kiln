//go:build unix

package gocache

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// errLocked reports a base another box is trimming.
var errLocked = errors.New("gocache: the base is being trimmed")

// lockBase takes the base's trim lock without waiting.
func lockBase(base string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(base, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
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
