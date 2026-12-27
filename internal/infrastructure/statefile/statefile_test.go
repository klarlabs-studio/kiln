//go:build unix

package statefile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestTheAnchorIsTheFolderAboveTheStateFolder(t *testing.T) {
	for path, want := range map[string]struct {
		base string
		dirs []string
		name string
	}{
		"/box/.kiln/state.json":       {"/box", []string{".kiln"}, "state.json"},
		".kiln/waiting-reruns.json":   {".", []string{".kiln"}, "waiting-reruns.json"},
		"/box/.kiln/sub/x.json":       {"/box", []string{".kiln", "sub"}, "x.json"},
		"/var/kiln/ledger.json":       {"/var/kiln", nil, "ledger.json"},
		"/a/.kiln/b/.kiln/state.json": {"/a/.kiln/b", []string{".kiln"}, "state.json"},
	} {
		base, dirs, name, err := split(path)
		if err != nil || base != want.base || !reflect.DeepEqual(dirs, want.dirs) || name != want.name {
			t.Errorf("%s: %q %q %q %v, want %+v", path, base, dirs, name, err, want)
		}
	}
	for _, path := range []string{"/box/.kiln", "/", "."} {
		if _, _, _, err := split(path); !errors.Is(err, ErrNotStateFile) {
			t.Errorf("%s: %v, want refused", path, err)
		}
	}
}

// The folders the operator names are theirs: a link there is taken as
// given (on macOS /var and /tmp are links).
func TestAFolderAboveTheStateFolderMayBeALink(t *testing.T) {
	real := t.TempDir()
	linked := filepath.Join(t.TempDir(), "box")
	if err := os.Symlink(real, linked); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(linked, ".kiln", "state.json")
	if err := Write(path, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path, 10)
	if err != nil || string(got) != "[]" {
		t.Fatalf("read back %q %v", got, err)
	}
	info, err := os.Stat(filepath.Join(real, ".kiln", "state.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("written as %v %v, want mode 0600", info, err)
	}
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(path, 10); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after the removal: %v, want not found", err)
	}
	if err := Remove(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a second removal: %v, want not found", err)
	}
}

func TestAStateFileOverItsLimitIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".kiln", "x.json")
	if err := Write(path, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(path, 4); !errors.Is(err, ErrNotStateFile) {
		t.Errorf("%v, want refused", err)
	}
	if got, err := Read(path, 5); err != nil || string(got) != "12345" {
		t.Errorf("at the limit: %q %v", got, err)
	}
}

// A link at the file's own name is replaced by a write, never written
// through, and removed as itself.
func TestALinkAtTheFileIsReplacedNotWrittenThrough(t *testing.T) {
	box, elsewhere := t.TempDir(), t.TempDir()
	target := filepath.Join(elsewhere, "x.json")
	if err := os.WriteFile(target, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(box, ".kiln", "x.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(target); string(got) != "theirs" {
		t.Errorf("written through the link: %q", got)
	}
	if got, err := Read(path, 10); err != nil || string(got) != "mine" {
		t.Errorf("read back %q %v", got, err)
	}
}

func TestOnlyAPlainNameIsUsed(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"", ".", "..", "a/b", "../x"} {
		if err := write(dir, []string{StateDir}, name, []byte("x"), 0o600); !errors.Is(err, ErrNotStateFile) {
			t.Errorf("write %q: %v, want refused", name, err)
		}
		if _, err := read(dir, []string{StateDir}, name, 10); !errors.Is(err, ErrNotStateFile) {
			t.Errorf("read %q: %v, want refused", name, err)
		}
		if err := remove(dir, []string{StateDir}, name); !errors.Is(err, ErrNotStateFile) {
			t.Errorf("remove %q: %v, want refused", name, err)
		}
		if err := write(dir, []string{name}, "x.json", []byte("x"), 0o600); !errors.Is(err, ErrNotStateFile) {
			t.Errorf("a folder named %q: %v, want refused", name, err)
		}
	}
}
