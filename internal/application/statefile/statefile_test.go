//go:build unix

package statefile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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

// The temporary name has a fixed length: a state file whose own name is
// near the system's limit is still written.
func TestALongNameIsStillWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".kiln", strings.Repeat("n", 250)+".json")
	if err := Write(path, []byte("x"), 0o600); err != nil {
		t.Fatalf("a 255-byte name: %v", err)
	}
}

// Another writer may replace the file between the open and the check, as
// every write here does: the read opens again and gets the new file. A
// file replaced on every try is refused; a link is refused at once.
func TestAFileReplacedWhileReadIsReadAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".kiln", "state.json")
	if err := Write(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	replace := func(content string) func(string) {
		return func(string) {
			if err := Write(path, []byte(content), 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	once := 0
	afterOpen = func(name string) {
		if once == 0 {
			replace("new")(name)
		}
		once++
	}
	t.Cleanup(func() { afterOpen = nil })
	if got, err := Read(path); err != nil || string(got) != "new" {
		t.Errorf("replaced once: %q %v, want the new file", got, err)
	}
	afterOpen = replace("again")
	if _, err := Read(path); !errors.Is(err, ErrNotStateFile) {
		t.Errorf("replaced on every try: %v, want refused", err)
	}
}

// A file's own limit holds on reading and writing alike.
func TestAFilesOwnLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".kiln", "small.json")
	if err := WriteLimit(path, []byte("12345"), 0o600, 4); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a write over its limit: %v", err)
	}
	if err := Write(path, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLimit(path, 4); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a read over its limit: %v", err)
	}
}

// A file with another name elsewhere is no plain state file either: it is
// read as nothing.
func TestAFileWithASecondNameIsRefused(t *testing.T) {
	box, elsewhere := t.TempDir(), t.TempDir()
	outside := filepath.Join(elsewhere, "theirs.json")
	if err := os.WriteFile(outside, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(box, ".kiln", "x.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, path); err != nil {
		t.Skipf("no second name here: %v", err)
	}
	if got, err := Read(path); !errors.Is(err, ErrNotStateFile) {
		t.Errorf("read %q, %v; want refused", got, err)
	}
}

// Remove removes a file or a link at the name, never a folder there.
func TestRemoveLeavesAFolderAtTheName(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".kiln", "x.json")
	if err := os.MkdirAll(path, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := Remove(path); !errors.Is(err, ErrNotStateFile) {
		t.Errorf("%v, want refused", err)
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Errorf("the folder is gone: %v", err)
	}
}

// The operator's part of the path is the system's to resolve: a link
// followed by ".." there means what it always meant.
func TestTheOperatorsPathIsResolvedAsGiven(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "data", "sub")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "box"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sub, filepath.Join(root, "box", "link")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "box", "link") + "/../ledger.json"
	if err := Write(path, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "ledger.json")); err != nil {
		t.Errorf("not written where the system resolves the path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "box", "ledger.json")); err == nil {
		t.Error("written where Clean folds the path")
	}
}
