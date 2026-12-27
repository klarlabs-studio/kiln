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
)

// A run without secrets can write in the box's directory. The held
// reruns' list is read as a plain file: no link followed, no waiting on a
// pipe, at most a small size (#412 review).

const heldList = `{"checked":"2026-12-27T10:00:00Z","reruns":[{"ref":"refs/pull/7/head","sha":"0123456789012345678901234567890123456789"}]}`

func readsHeldList(dir string) bool { _, ok := ReadWaitingReruns(dir); return ok }

func TestAHeldListThatIsAPipeIsNotWaitedOn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, WaitingRerunsFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() { done <- readsHeldList(dir) }()
	select {
	case ok := <-done:
		if ok {
			t.Error("read something from a pipe")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the read waits on the pipe")
	}
}

func TestAHeldListThatIsALinkIsNotFollowed(t *testing.T) {
	plain := t.TempDir()
	write(t, filepath.Join(plain, WaitingRerunsFile), []byte(heldList))
	if !readsHeldList(plain) {
		t.Fatal("the plain file was not read")
	}
	dir, elsewhere := t.TempDir(), t.TempDir()
	target := filepath.Join(elsewhere, "state.json")
	write(t, target, []byte(heldList))
	path := filepath.Join(dir, WaitingRerunsFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if readsHeldList(dir) {
		t.Error("read through a link")
	}
}

// The list holds a few refs: a small limit on reading and on writing, so a
// foreign file never becomes millions of entries, and an oversized list is
// not written.
func TestTheHeldListHasASmallLimit(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, WaitingRerunsFile), append([]byte(heldList[:len(heldList)-1]),
		append(bytes.Repeat([]byte(" "), maxHeldList), '}')...))
	if readsHeldList(dir) {
		t.Error("read a held list over its limit")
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

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
