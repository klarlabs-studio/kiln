//go:build !unix

package task

import "os"

// openSource opens a matched output for reading. Outside unix there are no
// named pipes or device files to land in a worktree; copyOut still checks
// that what it opened is a regular file.
func openSource(path string) (*os.File, error) {
	return os.Open(path)
}
