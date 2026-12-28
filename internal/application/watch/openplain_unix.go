//go:build unix

package watch

import (
	"os"
	"syscall"
)

// openPlain opens path for reading without following a link (O_NOFOLLOW)
// and without waiting on a pipe (O_NONBLOCK): the caller then takes only a
// regular file.
func openPlain(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // the box's own state file, opened as no link
}
