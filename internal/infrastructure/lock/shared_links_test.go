//go:build unix

package lock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// victim is a file another box user, or the operator, can write: what a
// box's untrusted run would have the next kiln overwrite (review of #284:
// .git/config, ~/.gitconfig, a key).
func victim(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// plant puts a link to target at name: a symlink, or a hard link.
func plant(t *testing.T, kind, target, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	var err error
	if kind == "symlink" {
		err = os.Symlink(target, name)
	} else {
		err = os.Link(target, name)
	}
	if err != nil {
		t.Skipf("cannot plant a %s here: %v", kind, err)
	}
}

// untouched fails unless the victim still holds what it held, with its mode.
func untouched(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "secret\n" || info.Mode().Perm() != 0o644 {
		t.Errorf("written through the planted link: %q, mode %o", data, info.Mode().Perm())
	}
}

// A run of one box can plant a symlink or a hard link at any name in the
// shared slot directory (review of #284). Whatever kiln then does under that
// name, it never writes, truncates or changes the mode of what the link
// names: every name is opened without following a link, and must be a
// regular file with one link.
func TestNoNameInTheSharedSlotsIsWrittenThroughALink(t *testing.T) {
	withUmask(t)
	for _, kind := range []string{"symlink", "hardlink"} {
		t.Run(kind+"/slot", func(t *testing.T) {
			dir, v := shared(t), victim(t)
			plant(t, kind, v, filepath.Join(dir, "0"))
			if l, err := NewSlots(dir, 1).TryAcquire("kiln watch /boxes/b"); err == nil {
				_ = l.Release()
			}
			untouched(t, v)
		})
		t.Run(kind+"/seq", func(t *testing.T) {
			slots, v := shared(t), victim(t)
			q := NewQueue(QueueDirFor(slots))
			plant(t, kind, v, filepath.Join(q.dir, seqFile))
			if tk, err := q.Join(t.Context(), unkeyedEntry("kiln watch /boxes/b")); err == nil {
				_ = tk.Leave()
			}
			untouched(t, v)
		})
		t.Run(kind+"/turn", func(t *testing.T) {
			slots, v := shared(t), victim(t)
			q := NewQueue(QueueDirFor(slots))
			tk, err := q.Join(t.Context(), pull("b", 1, "bbbb"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tk.Leave() }()
			_ = os.Remove(filepath.Join(q.dir, turnFile))
			plant(t, kind, v, filepath.Join(q.dir, turnFile))
			_ = tk.(*Ticket).Start(t.Context())
			untouched(t, v)
		})
		t.Run(kind+"/place", func(t *testing.T) {
			slots, v := shared(t), victim(t)
			q := NewQueue(QueueDirFor(slots))
			if _, err := q.Reserve(t.Context(), pull("b", 1, "bbbb")); err != nil {
				t.Fatal(err)
			}
			places, _ := filepath.Glob(filepath.Join(q.dir, placePrefix+"*"))
			if len(places) != 1 {
				t.Fatalf("places = %v, want the one reserved", places)
			}
			_ = os.Remove(places[0])
			plant(t, kind, v, places[0])
			// The box asks again, for the same revision: its place is dated
			// and rewritten.
			_, _ = q.Reserve(t.Context(), pull("b", 1, "bbbb"))
			untouched(t, v)
		})
		t.Run(kind+"/join", func(t *testing.T) {
			slots, v := shared(t), victim(t)
			q := NewQueue(QueueDirFor(slots))
			// The first place is made as .join-1, then renamed into line.
			plant(t, kind, v, filepath.Join(q.dir, joinPrefix+"1"))
			if tk, err := q.Join(t.Context(), unkeyedEntry("kiln watch /boxes/b")); err == nil {
				_ = tk.Leave()
			}
			untouched(t, v)
		})
	}
}

// What a box reads from a name in the shared directory is never another
// file's content: a planted link reads as nothing, not as what it names.
func TestNothingIsReadThroughALinkInTheSharedSlots(t *testing.T) {
	dir := shared(t)
	secret := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(secret, []byte("pid=7\ncommand=PRIVATE KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plant(t, "symlink", secret, filepath.Join(dir, "0"))
	if h := ReadHolder(filepath.Join(dir, "0")); strings.Contains(h.String(), "PRIVATE") {
		t.Errorf("the holder was read through a link: %s", h)
	}
}

// A shared slot directory that is not sticky lets one box unlink and replace
// another's entries; kiln refuses to take slots from it.
func TestASharedSlotDirectoryMustBeSticky(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if l, err := NewSlots(dir, 1).TryAcquire("kiln watch /boxes/b"); err == nil {
		_ = l.Release()
		t.Error("took a slot from a group-writable directory that is not sticky")
	}
}

// In a shared directory the holder record says no more than another box
// needs: no repository path, no pull request (review of #284).
func TestASharedSlotsHolderNamesNoRepository(t *testing.T) {
	dir := shared(t)
	l, err := NewSlots(dir, 1).TryAcquire("kiln watch /Users/_kiln-b/boxes/secret-repo pr#42")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Release() }()
	raw, err := os.ReadFile(filepath.Join(dir, "0"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-repo") || strings.Contains(string(raw), "pr#42") {
		t.Errorf("the shared holder record names the repository: %q", raw)
	}
}

// asAnotherBoxUser makes this process look like another box user to the
// lock package, so what it made reads as someone else's.
func asAnotherBoxUser(t *testing.T) {
	t.Helper()
	was := myUID
	myUID = func() int { return was() + 1 }
	t.Cleanup(func() { myUID = was })
}

// A slot another box user made is used, never written: its holder record,
// its content and its mode stay that user's (review of #284).
func TestAnotherBoxUsersSlotIsNeverWritten(t *testing.T) {
	dir := shared(t)
	path := filepath.Join(dir, "0")
	if err := os.WriteFile(path, []byte("theirs\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	asAnotherBoxUser(t)
	if l, err := NewSlots(dir, 1).TryAcquire("kiln watch /boxes/b"); err == nil {
		_ = l.Release()
	}
	info, _ := os.Stat(path)
	if data, _ := os.ReadFile(path); string(data) != "theirs\n" || info.Mode().Perm() != 0o640 {
		t.Errorf("another box user's slot was written: %q, mode %o", data, info.Mode().Perm())
	}
}

// A queue directory another box user owns, that user could rename away and
// replace with a link: refused.
func TestAQueueDirectoryAnotherBoxUserOwnsIsRefused(t *testing.T) {
	slots := shared(t)
	q := NewQueue(QueueDirFor(slots))
	tk, err := q.Join(t.Context(), unkeyedEntry("kiln watch /boxes/a"))
	if err != nil {
		t.Fatal(err)
	}
	_ = tk.Leave()
	asAnotherBoxUser(t)
	if _, err := q.Join(t.Context(), unkeyedEntry("kiln watch /boxes/b")); err == nil || !strings.Contains(err.Error(), "belongs to uid") {
		t.Errorf("Join = %v, want a refusal of a queue directory another box user owns", err)
	}
}

// Only a regular file is a slot: a FIFO planted under a slot's name is
// refused, never opened for writing or waited on (review of #284).
func TestAFIFOUnderASlotsNameIsRefused(t *testing.T) {
	dir := shared(t)
	if err := syscall.Mkfifo(filepath.Join(dir, "0"), 0o660); err != nil {
		t.Skipf("cannot make a FIFO here: %v", err)
	}
	l, err := NewSlots(dir, 1).TryAcquire("kiln watch /boxes/b")
	if err == nil {
		_ = l.Release()
		t.Fatal("took a slot that is a FIFO")
	}
	if !errors.Is(err, ErrUnsafeEntry) {
		t.Errorf("err = %v, want ErrUnsafeEntry", err)
	}
}

// The turn another box user recorded is theirs: this box's start does not
// rewrite it.
func TestAnotherBoxUsersTurnIsNotRewritten(t *testing.T) {
	slots := shared(t)
	q := NewQueue(QueueDirFor(slots))
	if err := q.locked(t.Context(), func(*slotEntry) error { return nil }); err != nil {
		t.Fatal(err)
	}
	turn := filepath.Join(q.dir, turnFile)
	if err := os.WriteFile(turn, []byte("aaaaaaaaaaaa\n"), 0o660); err != nil {
		t.Fatal(err)
	}
	if err := writeEntry(turn, []byte("bbbbbbbbbbbb\n")); err != nil {
		t.Fatalf("this uid's own turn: %v", err)
	}
	asAnotherBoxUser(t)
	if err := writeEntry(turn, []byte("cccccccccccc\n")); err == nil {
		t.Error("rewrote another box user's turn")
	}
	if data, _ := os.ReadFile(turn); string(data) != "bbbbbbbbbbbb\n" {
		t.Errorf("turn = %q", data)
	}
}

// A place in the shared line names no repository, ref or command: every
// member of the group can read it (review of #284).
func TestASharedPlaceNamesNoRepository(t *testing.T) {
	q := NewQueue(QueueDirFor(shared(t)))
	tk, err := q.Join(t.Context(), pull("secret-repo", 42, "bbbb"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tk.Leave() }()
	places, _ := filepath.Glob(filepath.Join(q.dir, placePrefix+"*"))
	if len(places) != 1 {
		t.Fatalf("places = %v", places)
	}
	raw, _ := os.ReadFile(places[0])
	for _, leak := range []string{"secret-repo", "pull/42", "pr#42", "/boxes/"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the shared place names %q: %q", leak, raw)
		}
	}
}
