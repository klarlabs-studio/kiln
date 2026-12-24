//go:build !unix

package lock

import "io/fs"

// fileUID cannot tell an owner here: every user run lock is refused.
func fileUID(fs.FileInfo) (int, bool) { return 0, false }
