//go:build unix

package freshcache

import (
	"errors"

	"golang.org/x/sys/unix"
)

// writableDir gives the box user write permission on the directory at path,
// never following a link: one swapped in for the directory is left alone.
// fchmodat with AT_SYMLINK_NOFOLLOW does it where the kernel offers it
// (macOS; Linux from 6.6); elsewhere the directory is opened without
// following a link and changed through its descriptor.
func writableDir(path string) error {
	err := chmodNoFollow(path)
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return unix.Fchmod(fd, 0o700)
}

// chmodNoFollow is fchmodat with AT_SYMLINK_NOFOLLOW; a test replaces it to
// take the descriptor path a kernel without fchmodat2 takes.
var chmodNoFollow = func(path string) error {
	return unix.Fchmodat(unix.AT_FDCWD, path, 0o700, unix.AT_SYMLINK_NOFOLLOW)
}
