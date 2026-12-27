//go:build !unix

package watch

import (
	"fmt"
	"os"
)

// openPlain opens path for reading after checking it is no link; where
// O_NOFOLLOW is missing the check and the open are two steps.
func openPlain(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", path, errNotHeldList)
	}
	return os.Open(path) //nolint:gosec // the box's own state file, checked as no link
}
