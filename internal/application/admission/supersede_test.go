package admission

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcli"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// history is a checkout of a ref that moved from older to newer, and a
// rewrite: a commit on another line, as a force-push leaves.
type history struct {
	dir                     string
	older, newer, rewritten string
}

func newHistory(t *testing.T) history {
	t.Helper()
	r := gittest.New(t)
	h := history{dir: r.Dir}
	h.older = r.Commit("first", "app.txt", "one\n")
	h.newer = r.Commit("second", "app.txt", "two\n")
	r.Git("checkout", "-q", "--orphan", "rewrite")
	h.rewritten = r.Commit("rewritten", "app.txt", "three\n")
	return h
}

// A revision takes the ref's place from another only when the ref moved on
// to it: never an older one, and, when history does not order them, only
// the head a box just fetched, of a revision its checkout has seen.
func TestTheRefsHistoryDecidesWhichRevisionTakesThePlace(t *testing.T) {
	h := newHistory(t)
	git := gitcli.New(execx.NewSystem())
	ctx := t.Context()
	unknown := "0123456789abcdef0123456789abcdef01234567"

	cases := []struct {
		name    string
		sha     string
		fetched bool
		waiting string
		want    bool
	}{
		{"a newer revision", h.newer, false, h.older, true},
		{"an older revision", h.older, true, h.newer, false},
		{"a rewrite the box just fetched", h.rewritten, true, h.newer, true},
		{"a rewrite asked for by hand", h.rewritten, false, h.newer, false},
		{"a revision this checkout never fetched is newer", h.newer, true, unknown, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Supersedes(ctx, git, h.dir, c.sha, c.fetched)(c.waiting); got != c.want {
				t.Errorf("Supersedes = %v, want %v", got, c.want)
			}
		})
	}
	if Supersedes(ctx, nil, h.dir, h.newer, true) != nil {
		t.Error("with no git, a judgment was made up")
	}
}

// realGate is one slot, already taken by something else, and the real queue
// in queueDir.
func realGate(t *testing.T) (g Gate, outside ports.BuildSlot, queueDir string) {
	t.Helper()
	dir := t.TempDir()
	outside, err := lock.NewSlots(dir, 1).TryAcquire("kiln run /elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	return Gate{
		Slots: lock.NewSlots(dir, 1), Queue: lock.NewQueue(lock.QueueDirFor(dir)),
		SlotWait: time.Minute, Poll: time.Millisecond,
	}, outside, lock.QueueDirFor(dir)
}

// revision is a box's pull request head in the checkout h.
func revision(ctx context.Context, h history, box, sha string) ports.QueueEntry {
	return ports.QueueEntry{
		Holder: "kiln watch " + box, Repo: "org/same", Ref: "refs/pull/5/head", SHA: sha,
		Priority:   ports.PriorityChange,
		Fetched:    true,
		Supersedes: Supersedes(ctx, gitcli.New(execx.NewSystem()), h.dir, sha, true),
	}
}

// waitIn admits e in the background and reports the result.
func waitIn(ctx context.Context, g Gate, e ports.QueueEntry) <-chan error {
	done := make(chan error, 1)
	go func() {
		slot, err := g.Admit(ctx, e)
		if err == nil {
			err = slot.Release()
		}
		done <- err
	}()
	return done
}

// Two checkouts of a repository, one waiting for a pull request's head and
// one whose tick found the machine full and only reserves the same head: the
// build waiting is not superseded, and it is the one that starts (#209
// review).
func TestOnTheRealLocksAReservationOfTheSameHeadDoesNotStopTheBuildWaiting(t *testing.T) {
	h := newHistory(t)
	g, outside, queueDir := realGate(t)

	waiting := waitIn(t.Context(), g, revision(t.Context(), h, "/boxes/one", h.newer))
	eventually(t, "the first box to wait", func() bool { return tickets(t, queueDir) == 1 })

	if _, err := g.Reserve(t.Context(), revision(t.Context(), h, "/boxes/two", h.newer)); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	// And a newer head only reserved does not stop it either.
	if _, err := g.Reserve(t.Context(), revision(t.Context(), h, "/boxes/two", h.rewritten)); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	time.Sleep(20 * time.Millisecond) // several looks
	_ = outside.Release()
	if err := <-waiting; err != nil {
		t.Errorf("the build waiting = %v, want it to start", err)
	}
}

// A box that fetched before a push asks for the older head while the newer
// one waits: the older one yields at once, and the newer one starts.
func TestOnTheRealLocksAnOlderHeadYieldsToTheOneWaiting(t *testing.T) {
	h := newHistory(t)
	g, outside, queueDir := realGate(t)

	current := waitIn(t.Context(), g, revision(t.Context(), h, "/boxes/current", h.newer))
	eventually(t, "the current head to wait", func() bool { return tickets(t, queueDir) == 1 })

	start := time.Now()
	stale := waitIn(t.Context(), g, revision(t.Context(), h, "/boxes/stale", h.older))
	if err := <-stale; !errors.Is(err, ports.ErrSuperseded) {
		t.Fatalf("the older head = %v, want ErrSuperseded", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("the older head waited %s before yielding", waited)
	}
	if _, err := g.Reserve(t.Context(), revision(t.Context(), h, "/boxes/stale", h.older)); !errors.Is(err, ports.ErrSuperseded) {
		t.Errorf("reserving the older head = %v, want ErrSuperseded", err)
	}

	_ = outside.Release()
	if err := <-current; err != nil {
		t.Errorf("the current head = %v, want it to start", err)
	}
}

// The author rewinds a pull request (`reset --hard HEAD~1`, force-pushed)
// while its newer head is only reserved: the tick that fetched the rewound
// head is authoritative about the ref, and nobody waits for the other one,
// so the rewound head takes the place rather than waiting out the
// reservation's 24 hours. A build actually waiting for the newer head keeps
// it (#209 review).
func TestOnTheRealLocksARewoundHeadTakesTheReservationOfTheOneItReplaced(t *testing.T) {
	h := newHistory(t)
	g, outside, queueDir := realGate(t)
	short := g
	short.SlotWait = 10 * time.Millisecond

	// The newer head waits and is deferred: its place is kept, unheld.
	_, err := short.Admit(t.Context(), revision(t.Context(), h, "/boxes/pr", h.newer))
	if d := deferral(t, err); !d.Kept {
		t.Fatalf("the newer head was not kept: %+v", d)
	}

	// The next tick fetches the rewound head: it takes the place.
	if _, err := g.Reserve(t.Context(), revision(t.Context(), h, "/boxes/pr", h.older)); err != nil {
		t.Fatalf("reserving the rewound head = %v, want it to take the place", err)
	}
	rewound := waitIn(t.Context(), g, revision(t.Context(), h, "/boxes/pr", h.older))
	eventually(t, "the rewound head to wait", func() bool { return tickets(t, queueDir) == 1 })
	_ = outside.Release()
	if err := <-rewound; err != nil {
		t.Fatalf("the rewound head = %v, want it to start", err)
	}

	// A head asked for by hand is not authoritative: an older one still
	// yields to a reservation.
	outside, err = lock.NewSlots(filepath.Dir(queueDir), 1).TryAcquire("kiln run /elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outside.Release() }()
	_, err = short.Admit(t.Context(), revision(t.Context(), h, "/boxes/pr", h.newer))
	if d := deferral(t, err); !d.Kept {
		t.Fatalf("the newer head was not kept: %+v", d)
	}
	byHand := revision(t.Context(), h, "/boxes/pr", h.older)
	byHand.Fetched = false
	if _, err := g.Reserve(t.Context(), byHand); !errors.Is(err, ports.ErrSuperseded) {
		t.Errorf("an older head asked for by hand = %v, want ErrSuperseded", err)
	}
}
