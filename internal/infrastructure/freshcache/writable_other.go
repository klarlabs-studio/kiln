//go:build !unix

package freshcache

import "os"

// writableDir gives the box user write permission on the directory at path.
// Where there are no symbolic links to follow in the unix sense, a plain
// change is what there is.
func writableDir(path string) error { return os.Chmod(path, 0o700) }
