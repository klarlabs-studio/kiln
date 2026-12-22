//go:build unix

package retryreq

import (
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
	if err := judgeDir(st.Mode&unix.S_IFMT == unix.S_IFDIR, int(st.Uid), modeOf(st.Mode), uid); err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	for dir := real; ; dir = filepath.Dir(dir) {
		if err := unix.Stat(dir, &st); err != nil {
			return err
		}
		if err := judgeAncestor(int(st.Uid), modeOf(st.Mode), uid); err != nil {
			return fmt.Errorf("%s %w", dir, err)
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
	if err := judgeFile(st.Mode&unix.S_IFMT == unix.S_IFREG, linksOf(st.Nlink), int(st.Uid), modeOf(st.Mode), st.Size, uid); err != nil {
		return nil, 0, err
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

// modeOf and linksOf carry a stat field whose type differs by platform (Mode
// is uint16 on darwin and uint32 on Linux, Nlink uint16 and uint64) into the
// rules, as toolguard's widen does: a plain conversion is needed on one
// platform and flagged as unneeded on the other.
func modeOf[T ~uint16 | ~uint32](v T) uint32 { return uint32(v) }

func linksOf[T ~uint16 | ~uint32 | ~uint64](v T) uint64 { return uint64(v) }
