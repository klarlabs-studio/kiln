package procsweep

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// sharedSweeper is a sweeper on a user other boxes run as too
// (KILN_SHARED_USER=1); held says whether this process holds the user's run
// lock.
func sharedSweeper(t *testing.T, tb *table, held *bool) *Sweeper {
	t.Helper()
	s := testSweeper(t, tb)
	s.Shared = true
	s.Held = func() bool { return *held }
	return s
}

// On a shared user a sweep happens only inside the user's run lock: Begin,
// Finish and Clean refuse without it, and signal nothing.
func TestOnASharedUserNoSweepRunsWithoutTheUserLock(t *testing.T) {
	tb := &table{procs: []Proc{{PID: 400, PPID: 1, UID: 450, Start: time.Now().Add(time.Hour)}}}
	held := false
	s := sharedSweeper(t, tb, &held)

	if _, err := s.Begin(t.Context(), "/box/a"); !errors.Is(err, ErrSweepWithoutLock) {
		t.Errorf("Begin without the lock: %v, want ErrSweepWithoutLock", err)
	}
	if err := s.Clean(t.Context(), "/box/a"); !errors.Is(err, ErrSweepWithoutLock) {
		t.Errorf("Clean without the lock: %v, want ErrSweepWithoutLock", err)
	}
	held = true
	sweep, err := s.Begin(t.Context(), "/box/a")
	if err != nil {
		t.Fatal(err)
	}
	held = false
	if err := sweep.Finish(t.Context()); !errors.Is(err, ErrSweepWithoutLock) {
		t.Errorf("Finish without the lock: %v, want ErrSweepWithoutLock", err)
	}
	if len(tb.sent) != 0 {
		t.Errorf("signalled %v without the lock", tb.sent)
	}
}

// kiln is killed during a run without secrets of box A: the kernel drops
// the user lock, and A's processes live on. Box B's trusted run takes the
// lock and sweeps them before anything is compared, whichever box they
// belonged to: Clean on a shared user sweeps from every pending record of
// the user, and clears them all.
func TestATrustedRunOnASharedUserSweepsASiblingsDeadRun(t *testing.T) {
	tb := &table{}
	held := true
	a := sharedSweeper(t, tb, &held)
	if _, err := a.Begin(t.Context(), "/boxes/a"); err != nil {
		t.Fatal(err)
	}
	// Box c's kiln was killed in an earlier run too: two pending records.
	if _, err := a.Begin(t.Context(), "/boxes/c"); err != nil {
		t.Fatal(err)
	}
	// A's kiln is killed; its run left a process behind, hanging off launchd.
	tb.procs = []Proc{
		{PID: 1, PPID: 0, UID: 0, Start: time.Now().Add(-48 * time.Hour), Name: "launchd"},
		{PID: 400, PPID: 1, UID: 450, Start: time.Now().Add(time.Second), Name: "a's escapee"},
		{PID: 101, PPID: 1, UID: 450, Start: time.Now().Add(time.Minute), Name: "kiln (box b)"},
	}
	b := sharedSweeper(t, tb, &held)
	b.Dir, b.Self = a.Dir, 101

	if err := b.Clean(t.Context(), "/boxes/b"); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if !slices.Equal(tb.killed, []int{400}) {
		t.Errorf("killed %v, want box a's leftover [400]", tb.killed)
	}
	if n := records(t, b); n != 0 {
		t.Errorf("%d record(s) left after the sweep proved them clean", n)
	}
}

// A user without the mark keeps today's rule: a trusted run sweeps from its
// own repository's record only. Another box of the user may be running.
func TestAnUnsharedUsersCleanSweepsOnlyItsOwnRecord(t *testing.T) {
	tb := &table{}
	a := testSweeper(t, tb)
	if _, err := a.Begin(t.Context(), "/boxes/a"); err != nil {
		t.Fatal(err)
	}
	tb.procs = []Proc{{PID: 400, PPID: 1, UID: 450, Start: time.Now().Add(time.Second), Name: "a's build, running"}}
	b := testSweeper(t, tb)
	b.Dir, b.Self = a.Dir, 101
	if err := b.Clean(t.Context(), "/boxes/b"); err != nil {
		t.Fatal(err)
	}
	if len(tb.sent) != 0 {
		t.Errorf("signalled %v: box a's run is not b's to sweep", tb.sent)
	}
}
