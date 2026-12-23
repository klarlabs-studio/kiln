//go:build !unix

package refusal

import (
	"fmt"
	"os"
)

// openRecord opens path for reading after checking it is no link; where
// O_NOFOLLOW is missing the check and the open are two steps.
func openRecord(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", path, errNotARecord)
	}
	return os.Open(path) //nolint:gosec // kiln's own record
}
