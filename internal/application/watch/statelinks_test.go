//go:build unix

package watch

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/statefile"
)

// A run without secrets can write in the box's directory. The box's state
// files are read without waiting on a pipe, without following a link, and
// only up to a size; and with .kiln itself a link, nothing is read, written
// or removed through it (#412 review).

const heldList = `{"checked":"2026-12-27T10:00:00Z","reruns":[{"ref":"refs/pull/7/head","sha":"0123456789012345678901234567890123456789"}]}`

// readers are the box's state file readers, each with a plain content it
// reads and reporting whether it read anything.
var readers = map[string]struct {
	file, sample string
	read         func(dir string) bool
}{
	"held reruns": {WaitingRerunsFile, heldList, func(dir string) bool { _, ok := ReadWaitingReruns(dir); return ok }},
	"waiting tags": {WaitingTagsFile, `{"checked":"2026-12-27T10:00:00Z","tags":[]}`,
		func(dir string) bool { _, ok := ReadWaitingTags(dir); return ok }},
	"discovered": {DiscoveredFile, `{"refs/pull/7/head 01":"2026-12-27T10:00:00Z"}`,
		func(dir string) bool { return len(loadDiscoveries(dir)) > 0 }},
	"baseline": {BaselineFile, `{"recorded":"2026-12-27T10:00:00Z","tags":{}}`, func(dir string) bool {
		b, err := LoadBaseline(dir)
		return err == nil && b != nil
	}},
}

// within fails the test when read does not return in time: a pipe would
// hold it forever.
func within(t *testing.T, read func() bool) bool {
	t.Helper()
	done := make(chan bool, 1)
	go func() { done <- read() }()
	select {
	case ok := <-done:
		return ok
	case <-time.After(10 * time.Second):
		t.Fatal("the read waits on the state file")
		return false
	}
}

func TestAStateFileThatIsAPipeIsNotWaitedOn(t *testing.T) {
	for name, r := range readers {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, r.file)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			if within(t, func() bool { return r.read(dir) }) {
				t.Error("read something from a pipe")
			}
		})
	}
}

func TestAStateFileThatIsALinkIsNotFollowed(t *testing.T) {
	for name, r := range readers {
		t.Run(name, func(t *testing.T) {
			dir, elsewhere := t.TempDir(), t.TempDir()
			target := filepath.Join(elsewhere, "state.json")
			write(t, target, []byte(r.sample))
			// The control: the same content as a plain file is read.
			plain := t.TempDir()
			write(t, filepath.Join(plain, r.file), []byte(r.sample))
			if !r.read(plain) {
				t.Fatal("the plain file was not read")
			}
			path := filepath.Join(dir, r.file)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			if r.read(dir) {
				t.Error("read through a link")
			}
		})
	}
}

func TestAnOversizedStateFileIsNotRead(t *testing.T) {
	dir := t.TempDir()
	big := append([]byte(heldList[:len(heldList)-1]), bytes.Repeat([]byte(" "), statefile.MaxSize)...)
	write(t, filepath.Join(dir, WaitingRerunsFile), append(big, '}'))
	if _, ok := ReadWaitingReruns(dir); ok {
		t.Error("read a held list over the state file limit")
	}
	write(t, filepath.Join(dir, WaitingRerunsFile), []byte(heldList))
	if w, ok := ReadWaitingReruns(dir); !ok || len(w.Reruns) != 1 {
		t.Errorf("a plain held list was not read: %+v %v", w, ok)
	}
}

// linkedStateDir is a box whose .kiln is a link to another folder holding
// a held list.
func linkedStateDir(t *testing.T) (dir, elsewhere string) {
	t.Helper()
	dir, elsewhere = t.TempDir(), t.TempDir()
	write(t, filepath.Join(elsewhere, filepath.Base(WaitingRerunsFile)), []byte(heldList))
	if err := os.Symlink(elsewhere, filepath.Join(dir, ".kiln")); err != nil {
		t.Fatal(err)
	}
	return dir, elsewhere
}

func TestALinkedStateFolderIsNotReadThrough(t *testing.T) {
	dir, _ := linkedStateDir(t)
	if _, ok := ReadWaitingReruns(dir); ok {
		t.Error("read the held list through a linked .kiln")
	}
}

func TestALinkedStateFolderIsNotRemovedThrough(t *testing.T) {
	dir, elsewhere := linkedStateDir(t)
	(&Watcher{Dir: dir}).forgetWaitingReruns()
	if _, err := os.Lstat(filepath.Join(elsewhere, filepath.Base(WaitingRerunsFile))); err != nil {
		t.Errorf("the other folder's file was removed: %v", err)
	}
}

func TestALinkedStateFolderIsNotWrittenThrough(t *testing.T) {
	dir, elsewhere := linkedStateDir(t)
	w := &Watcher{Dir: dir}
	w.sayWaitingReruns(Result{})
	if err := (discoveries{"refs/pull/7/head 01": time.Now()}).save(dir, time.Now()); err == nil {
		t.Error("the discovered list was written through a linked .kiln")
	}
	if err := SaveBaseline(dir, &Baseline{}); err == nil {
		t.Error("the baseline was written through a linked .kiln")
	}
	entries, err := os.ReadDir(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("the other folder holds %d entries, want only its own", len(entries))
	}
	got, err := os.ReadFile(filepath.Join(elsewhere, filepath.Base(WaitingRerunsFile)))
	if err != nil || string(got) != heldList {
		t.Errorf("the other folder's file changed: %q %v", got, err)
	}
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A baseline counts every pull ref, closed ones too: one over a megabyte
// is read back as written (#412 review). The baseline keeps the state file
// limit, 64 MiB; only the held reruns' list has a small one of its own.
func TestABaselineOverAMegabyteIsReadBack(t *testing.T) {
	dir := t.TempDir()
	b := &Baseline{Recorded: time.Now().UTC(), Tags: map[string]string{}, Pulls: map[string]string{}}
	for i := range 20000 {
		b.Pulls[fmt.Sprintf("refs/pull/%d/head", i)] = fmt.Sprintf("%040x", i)
	}
	if err := SaveBaseline(dir, b); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dir, BaselineFile)); err != nil || info.Size() <= 1<<20 {
		t.Fatalf("the baseline is %v bytes (%v), want over a megabyte", info, err)
	}
	got, err := LoadBaseline(dir)
	if err != nil || got == nil || len(got.Pulls) != 20000 {
		t.Fatalf("read back: %v, err %v", got != nil, err)
	}
}

// The held reruns' list holds a few refs: it has a small limit of its own,
// on reading and on writing, so a foreign file never becomes millions of
// entries, and an oversized list is not written.
func TestTheHeldListHasASmallLimit(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, WaitingRerunsFile), append([]byte(heldList[:len(heldList)-1]),
		append(bytes.Repeat([]byte(" "), maxHeldList), '}')...))
	if _, ok := ReadWaitingReruns(dir); ok {
		t.Error("read a held list over its own limit")
	}
	write(t, filepath.Join(dir, WaitingRerunsFile), []byte(heldList))
	var many Result
	for i := range 3000 {
		many.Waiting = append(many.Waiting, Wait{Idle: true,
			Job: Job{Ref: fmt.Sprintf("refs/pull/%d/head", i), SHA: fmt.Sprintf("%040x", i)}})
	}
	(&Watcher{Dir: dir}).sayWaitingReruns(many)
	if got, ok := ReadWaitingReruns(dir); !ok || len(got.Reruns) != 1 {
		t.Errorf("an oversized list replaced the last one: %d entries, read %v", len(got.Reruns), ok)
	}
}
