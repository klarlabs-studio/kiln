//go:build unix

package retryreq

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// trustedDir holds when path is a directory, not a link, owned by uid and
// not writable by group or others, and every ancestor of it (links
// resolved) is root's or uid's and either not writable by group or others,
// or root's and sticky. Only uid, or root, can then put a request in it.
func trustedDir(path string, uid int) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return errors.New("not a directory (a link is not followed)")
	case int(st.Uid) != uid:
		return fmt.Errorf("owned by uid %d, not the operator's %d", st.Uid, uid)
	case st.Mode&0o022 != 0:
		return fmt.Errorf("mode %o: writable by group or others", st.Mode&0o7777)
	}
	real, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	for dir := real; ; dir = filepath.Dir(dir) {
		if err := unix.Stat(dir, &st); err != nil {
			return err
		}
		root := st.Uid == 0
		rootSticky := root && st.Mode&unix.S_ISVTX != 0
		switch {
		case !root && int(st.Uid) != uid:
			return fmt.Errorf("%s is owned by uid %d", dir, st.Uid)
		case st.Mode&0o022 != 0 && !rootSticky:
			return fmt.Errorf("%s (mode %o) is writable by group or others", dir, st.Mode&0o7777)
		}
		if parent := filepath.Dir(dir); parent == dir {
			return nil
		}
	}
}

// openTrusted reads a request file without following a link, and checks the
// descriptor it read: a regular file with one link, owned by uid, not
// writable by group or others, at most MaxSize. It returns the owner's uid.
func openTrusted(path string, uid int) ([]byte, int, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("not opened without following a link: %w", err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, 0, err
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return nil, 0, errors.New("not a regular file")
	case st.Nlink != 1:
		return nil, 0, fmt.Errorf("%d links", st.Nlink)
	case int(st.Uid) != uid:
		return nil, 0, fmt.Errorf("owned by uid %d, not the operator's %d", st.Uid, uid)
	case st.Mode&0o022 != 0:
		return nil, 0, fmt.Errorf("mode %o: writable by group or others", st.Mode&0o7777)
	case st.Size > MaxSize:
		return nil, 0, fmt.Errorf("%d bytes, over %d", st.Size, MaxSize)
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxSize+1))
	if err != nil {
		return nil, 0, err
	}
	if len(raw) > MaxSize {
		return nil, 0, fmt.Errorf("over %d bytes", MaxSize)
	}
	return raw, int(st.Uid), nil
}
