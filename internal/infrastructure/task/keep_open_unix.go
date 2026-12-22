//go:build unix

package task

import (
	"os"
	"syscall"
)

// openSource opens a matched output for reading without following a link
// and without waiting.
//
// O_NOFOLLOW: matchWithin resolved the path, but the tree is the build's and
// a link can take the file's place before the open. O_NONBLOCK: opening a
// named pipe for reading waits for a writer that never comes, and would stall
// the run before copyOut could look at what it opened. It changes nothing for
// a regular file, the only kind copyOut reads.
func openSource(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
