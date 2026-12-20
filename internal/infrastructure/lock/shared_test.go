//go:build unix

package lock

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// shared makes dir a slot directory several box users share (ADR 0017):
// the _kiln group's, group-writable and sticky. The script makes it 3770; setgid is
// what Linux needs to hand the group on, and macOS hands it on anyway (and
// refuses it here, on a temporary directory of another group).
func shared(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	// Sticky (review of #284): no box unlinks or renames another's entries.
	if err := os.Chmod(dir, fs.ModeSticky|0o770); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(dir, fs.ModeSticky|fs.ModeSetgid|0o770)
	// The per-machine salt the install script makes, root's (#288).
	plantSalt(t, dir, "0123456789abcdef0123456789abcdef", 0o640)
	return dir
}

// withUmask runs under the umask a launchd or systemd unit gives a box.
func withUmask(t *testing.T) {
	t.Helper()
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
}

func perm(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode() & (fs.ModePerm | fs.ModeSetgid | fs.ModeSticky)
}

// In a shared slot directory every box user takes the same slots (ADR 0017,
// change 2), so a slot one box made must be one the others can open and
// lock: group read and write, whatever the umask.
func TestASlotInASharedDirectoryIsTheGroups(t *testing.T) {
	withUmask(t)
	dir := shared(t)
	l, err := NewSlots(dir, 1).TryAcquire("kiln watch /boxes/a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Release() }()
	if got := perm(t, filepath.Join(dir, "0")); got != 0o660 {
		t.Errorf("slot mode = %o, want 660", got)
	}
}

// A box's own slot directory stays its own: 0600, as before.
func TestASlotInAPrivateDirectoryIsTheBoxs(t *testing.T) {
	withUmask(t)
	dir := t.TempDir()
	l, err := NewSlots(dir, 1).TryAcquire("kiln watch /boxes/a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Release() }()
	if got := perm(t, filepath.Join(dir, "0")); got != 0o600 {
		t.Errorf("slot mode = %o, want 600", got)
	}
}

// The line beside shared slots is the group's too: its directory, its
// counter and every place in it.
func TestTheQueueBesideSharedSlotsIsTheGroups(t *testing.T) {
	withUmask(t)
	dir := QueueDirFor(shared(t))
	q := NewQueue(dir)
	tk := join(t, q, pull("o/a", 1, "aaaa"))
	defer func() { _ = tk.Leave() }()
	// Starting records the turn, a file of its own.
	if err := tk.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := perm(t, dir), perm(t, filepath.Dir(dir)); got != want {
		t.Errorf("queue directory mode = %o, want the slot directory's, %o", got, want)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("queue holds %v, %v", entries, err)
	}
	for _, e := range entries {
		if got := perm(t, filepath.Join(dir, e.Name())); got != 0o660 {
			t.Errorf("%s mode = %o, want 660", e.Name(), got)
		}
	}
}
