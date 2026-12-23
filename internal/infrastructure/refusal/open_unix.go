//go:build unix

package refusal

import (
	"os"

	"golang.org/x/sys/unix"
)

// openRecord opens path for reading without following a link (O_NOFOLLOW)
// and without waiting on a pipe (O_NONBLOCK): Read then refuses anything
// but a regular file.
func openRecord(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // kiln's own record, opened as no link
}
