//go:build unix

package freshcache

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// On a kernel without fchmodat2 (Linux before 6.6) the directory is opened
// without following a link and changed through its descriptor: a read-only
// directory is made writable, and a link in its place is left alone.
func TestWithoutFchmodat2TheDirectoryIsChangedThroughItsDescriptor(t *testing.T) {
	old := chmodNoFollow
	chmodNoFollow = func(string) error { return unix.EOPNOTSUPP }
	t.Cleanup(func() { chmodNoFollow = old })

	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := writableDir(dir); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("mode %v, want 0700", fi.Mode().Perm())
	}

	target := filepath.Join(t.TempDir(), "target")
	if err := os.Mkdir(target, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(target, 0o700) })
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writableDir(link); err == nil {
		t.Error("a link was opened as a directory")
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o555 {
		t.Errorf("the link's target became %v", fi.Mode().Perm())
	}
}
