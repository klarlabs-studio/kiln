//go:build unix

package store

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// The ledger is the box's state like the lists a tick leaves (#412
// review): a run without secrets can write in the box's directory, so
// from .kiln down nothing is followed when it is a link, and a pipe is
// never waited on.

const otherLedger = "[]\n"

func TestALedgerBehindALinkedStateFolderIsNeitherReadNorWritten(t *testing.T) {
	box, elsewhere := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(elsewhere, "state.json"), []byte(otherLedger), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(box, ".kiln")); err != nil {
		t.Fatal(err)
	}
	f := NewFile(filepath.Join(box, ".kiln", "state.json"))
	if _, err := f.List(); err == nil {
		t.Error("read the ledger through a linked .kiln")
	}
	if err := f.Save(run.New("0123456789012345678901234567890123456789", "refs/heads/main", "push", false, "o/r")); err == nil {
		t.Error("wrote the ledger through a linked .kiln")
	}
	entries, err := os.ReadDir(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(elsewhere, "state.json"))
	if len(entries) != 1 || err != nil || string(got) != otherLedger {
		t.Errorf("the other folder changed: %d entries, %q %v", len(entries), got, err)
	}
}

func TestALedgerThatIsALinkOrAPipeIsNotRead(t *testing.T) {
	t.Run("a link", func(t *testing.T) {
		box, elsewhere := t.TempDir(), t.TempDir()
		target := filepath.Join(elsewhere, "state.json")
		if err := os.WriteFile(target, []byte(otherLedger), 0o600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(box, ".kiln", "state.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFile(path).List(); err == nil {
			t.Error("read the ledger through a link")
		}
	})
	t.Run("a pipe", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".kiln", "state.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := NewFile(path).List(); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Error("read a ledger from a pipe")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the read waits on a pipe")
		}
	})
}

// A ledger the operator placed outside .kiln, in a folder not made yet, is
// made with its folder, as before (#412 review).
func TestALedgerInAFolderNotMadeYetIsMadeWithIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not", "made", "yet", "ledger.json")
	f := NewFile(path)
	if err := f.Save(run.New("0123456789012345678901234567890123456789", "refs/heads/main", "push", false, "o/r")); err != nil {
		t.Fatal(err)
	}
	if runs, err := f.List(); err != nil || len(runs) != 1 {
		t.Errorf("read back %d runs, err %v", len(runs), err)
	}
}
