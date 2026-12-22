//go:build unix

package prove

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// openTimings opens the timings file as the gate left it, without
// following a link or blocking on a FIFO, and accepts only a regular file
// of the gate's own (#192 review): the descriptor's own fstat decides, so
// nothing can be swapped in between a check and the read.
func openTimings(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, missing(err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, errors.New("the timings file could not be examined")
	}
	if why := judgeTimingsFile(st.Mode&unix.S_IFMT == unix.S_IFREG, int(st.Uid), linkCount(st.Nlink), os.Getuid()); why != "" {
		_ = unix.Close(fd)
		return nil, errors.New(why)
	}
	return os.NewFile(uintptr(fd), path), nil
}

// linkCount carries Stat_t.Nlink, uint16 on darwin and uint64 on Linux.
func linkCount[T ~uint16 | ~uint32 | ~uint64](v T) uint64 { return uint64(v) }
