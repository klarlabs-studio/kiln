//go:build !unix

package statefile

import "io/fs"

// links is one where the system doesn't say.
func links(fs.FileInfo) uint64 { return 1 }
