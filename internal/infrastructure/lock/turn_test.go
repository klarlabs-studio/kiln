package lock

import (
	"slices"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// startBuild joins e and starts it at once, as the gate does once a slot is
// free: the build takes its turn.
func startBuild(t *testing.T, q *Queue, e ports.QueueEntry) {
	t.Helper()
	tk := join(t, q, e)
	if err := tk.Start(t.Context()); err != nil {
		t.Fatalf("Start %s: %v", e.Holder, err)
	}
}

// #217: a box with a backlog had its other pull requests renumbered when its
// first build started, so a box that came to wait during that build stood
// behind the backlog's next one. The box whose build ran last goes behind
// every other box waiting, whatever the numbers say.
func TestTheBoxThatJustBuiltGoesBehindABoxWaitingInLine(t *testing.T) {
	q := NewQueue(t.TempDir())
	// r deferred its backlog once: two reservations.
	for n, sha := range []string{"r1", "r2"} {
		_ = join(t, q, pull("r", n+1, sha)).Keep()
	}
	startBuild(t, q, pull("r", 1, "r1"))

	// s comes to wait while r1 builds.
	s := join(t, q, pull("s", 1, "s1"))

	// r1 is done; r2 comes back for the slot.
	r2 := join(t, q, pull("r", 2, "r2"))
	if got := commands(look(t, r2).Ahead); !slices.Equal(got, []string{pull("s", 1, "").Holder}) {
		t.Errorf("r2 waits behind %v, want s, which waited while r1 built", got)
	}
	if v := look(t, s); v.Place != 0 || len(v.Ahead) != 0 {
		t.Errorf("s sees %+v, want first with nobody ahead", v)
	}
	_ = r2.Leave()
	_ = s.Leave()
}

// #217: a box that deferred and went away until its next tick kept only a
// reservation, which held nobody up, so the box that held the slot took it
// again before the deferred box's next tick, PR after PR. The box whose build
// ran last waits for another box's fresh reservation; nobody else does, and
// it waits only for HandoffGrace.
func TestTheBoxThatJustBuiltWaitsForAnotherBoxsFreshReservation(t *testing.T) {
	q := NewQueue(t.TempDir())
	startBuild(t, q, pull("r", 1, "r1"))
	// s asks while r1 builds, finds the machine full and goes until its
	// next tick.
	_ = join(t, q, pull("s", 1, "s1")).Keep()

	r2 := join(t, q, pull("r", 2, "r2"))
	v := look(t, r2)
	if got := commands(v.Ahead); !slices.Equal(got, []string{pull("s", 1, "").Holder}) {
		t.Errorf("r2 waits behind %v, want s's reservation", got)
	}
	if v.Place != 1 {
		t.Errorf("r2 is %d in line, want 1", v.Place)
	}

	// A third box, which did not just build, waits for nobody: s's
	// reservation holds it up no more than before, and r2 goes behind it.
	u := join(t, q, pull("u", 1, "u1"))
	if v := look(t, u); len(v.Ahead) != 0 || v.Place != 1 {
		t.Errorf("u sees %+v, want nobody waiting ahead, behind s's reservation only", v)
	}
	if got := commands(look(t, r2).Ahead); !slices.Equal(got, []string{pull("s", 1, "").Holder, pull("u", 1, "").Holder}) {
		t.Errorf("r2 waits behind %v, want s's reservation and u", got)
	}
	_ = u.Leave()

	// s never comes back: past the grace, r2 waits for nobody.
	q.now = func() time.Time { return time.Now().Add(HandoffGrace + time.Second) }
	if got := look(t, r2).Ahead; len(got) != 0 {
		t.Errorf("past the grace r2 still waits behind %v", got)
	}
	_ = r2.Leave()
}

// The yield is a turn, not a ban: once s has built, r is no longer the box
// that built last, and the line's order is the usual one again.
func TestTurnsAlternateBetweenTwoBoxes(t *testing.T) {
	q := NewQueue(t.TempDir())
	startBuild(t, q, pull("r", 1, "r1"))
	r2 := join(t, q, pull("r", 2, "r2"))
	s := join(t, q, pull("s", 1, "s1"))
	if got := commands(look(t, r2).Ahead); !slices.Equal(got, []string{pull("s", 1, "").Holder}) {
		t.Fatalf("r2 waits behind %v, want s", got)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	s2 := join(t, q, pull("s", 2, "s2"))
	if v := look(t, r2); len(v.Ahead) != 0 || v.Place != 0 {
		t.Errorf("after s built, r2 sees %+v, want first", v)
	}
	if got := commands(look(t, s2).Ahead); !slices.Equal(got, []string{pull("r", 2, "").Holder}) {
		t.Errorf("s2 waits behind %v, want r2", got)
	}
	_ = r2.Leave()
	_ = s2.Leave()
}

// A turn does not reorder priorities: the box that built last still builds
// its default branch ahead of another box's pull request.
func TestTheBoxThatJustBuiltKeepsItsDefaultBranchAhead(t *testing.T) {
	q := NewQueue(t.TempDir())
	startBuild(t, q, pull("r", 1, "r1"))
	s := join(t, q, pull("s", 1, "s1"))
	main := join(t, q, ports.QueueEntry{
		Holder: "kiln watch /boxes/r main", Repo: "org/r", Ref: "refs/heads/main",
		SHA: "rm", Priority: ports.PriorityTrunk,
	})
	if v := look(t, main); len(v.Ahead) != 0 || v.Place != 0 {
		t.Errorf("r's main sees %+v, want first, ahead of s's pull request", v)
	}
	_ = main.Leave()
	_ = s.Leave()
}
