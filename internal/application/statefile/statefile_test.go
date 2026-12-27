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
	got, err := Read(path)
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
	if _, err := Read(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after the removal: %v, want not found", err)
	}
	if err := Remove(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a second removal: %v, want not found", err)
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
	if got, err := Read(path); err != nil || string(got) != "mine" {
		t.Errorf("read back %q %v", got, err)
	}
}

func TestOnlyAPlainNameIsUsed(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b", "../x"} {
		if err := plainName(name); !errors.Is(err, ErrNotStateFile) {
			t.Errorf("%q: %v, want refused", name, err)
		}
	}
	if err := plainName("x.json"); err != nil {
		t.Errorf("a plain name: %v", err)
	}
}

// One limit for reading and writing: what Write took, Read gives back;
// above it Write refuses with a clear error and leaves nothing (#412
// review).
func TestWriteRefusesWhatReadWouldNotTake(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".kiln", "big.json")
	err := Write(path, make([]byte, MaxSize+1), 0o600)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("%v, want refused as too large", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("left a file behind: %v", err)
	}
	if err := Write(path, make([]byte, MaxSize), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(path); err != nil || int64(len(got)) != MaxSize {
		t.Errorf("read back %d bytes, err %v", len(got), err)
	}
}

// A link that stays inside the box's directory is still a link: .kiln
// linked to another folder of the box, or a state file linked to another
// state file, is refused.
func TestALinkInsideTheBoxIsStillRefused(t *testing.T) {
	box := t.TempDir()
	other := filepath.Join(box, "other")
	if err := os.MkdirAll(other, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "x.json"), []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(box, ".kiln")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(box, ".kiln", "x.json")
	if _, err := Read(path); !errors.Is(err, ErrNotStateFile) {
		t.Errorf("read through a linked .kiln inside the box: %v", err)
	}
	if err := Write(path, []byte("mine"), 0o600); !errors.Is(err, ErrNotStateFile) {
		t.Errorf("wrote through a linked .kiln inside the box: %v", err)
	}
	if err := Remove(path); !errors.Is(err, ErrNotStateFile) {
		t.Errorf("removed through a linked .kiln inside the box: %v", err)
	}

	box2 := t.TempDir()
	state := filepath.Join(box2, ".kiln")
	if err := os.MkdirAll(state, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "a.json"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.json", filepath.Join(state, "b.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(filepath.Join(state, "b.json")); !errors.Is(err, ErrNotStateFile) {
		t.Errorf("read a state file through a link to another: %v", err)
	}
}
