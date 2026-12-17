package lock

import (
	"os"
	"path/filepath"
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

// keptAt keeps tk's place as if at t: the place's date is the queue's clock.
func keptAt(t *testing.T, q *Queue, tk *Ticket, at time.Time) {
	t.Helper()
	was := q.now
	q.now = func() time.Time { return at }
	defer func() { q.now = was }()
	if err := tk.Keep(); err != nil {
		t.Fatal(err)
	}
}

// at sets the queue's clock to t.
func at(q *Queue, t time.Time) { q.now = func() time.Time { return t } }

// waitsForS reports whether r's next build waits for s's reservation.
func waitsForS(t *testing.T, r2 *Ticket) bool {
	t.Helper()
	return slices.Contains(commands(look(t, r2).Ahead), pull("s", 1, "").Holder)
}

// The review of #221: a box on the half-hour interval ticks at T, waits the
// slot wait and keeps its place at T+15m+δ, and is back at T+30m plus its
// fetch and launchd's lateness. A grace counted from the place's date ran
// out just as it came back. A place that says when its box is due is waited
// for until then and the slack.
func TestABoxDueBackAtItsNextTickIsWaitedForUntilThen(t *testing.T) {
	q := NewQueue(t.TempDir())
	start := time.Now()
	startBuild(t, q, pull("r", 1, "r1"))
	s := pull("s", 1, "s1")
	s.Due = start.Add(30 * time.Minute)
	keptAt(t, q, join(t, q, s), start.Add(15*time.Minute+30*time.Second))

	r2 := join(t, q, pull("r", 2, "r2"))
	at(q, start.Add(33*time.Minute)) // s's tick started late
	if !waitsForS(t, r2) {
		t.Error("at T+33m r2 does not wait for s, due back at T+30m")
	}
	at(q, s.Due.Add(HandoffSlack+time.Second))
	if waitsForS(t, r2) {
		t.Error("past s's due time and the slack r2 still waits for it")
	}
	_ = r2.Leave()
}

// A place that does not say when its box is back, from a box installed
// before boxes knew their interval, is waited for HandoffGrace: longer than
// the half-hour interval less the slot wait.
func TestAPlaceWithoutADueTimeIsWaitedForTheGrace(t *testing.T) {
	if HandoffGrace <= 30*time.Minute-DefaultSlotWait {
		t.Fatalf("HandoffGrace %s ends before a half-hour box that waited %s is back", HandoffGrace, DefaultSlotWait)
	}
	q := NewQueue(t.TempDir())
	kept := time.Now()
	// r2 is reserved before s asks, so s is ahead of it only by the turn.
	_ = join(t, q, pull("r", 2, "r2")).Keep()
	startBuild(t, q, pull("r", 1, "r1"))
	keptAt(t, q, join(t, q, pull("s", 1, "s1")), kept)
	r2 := join(t, q, pull("r", 2, "r2"))

	at(q, kept.Add(HandoffGrace-time.Minute))
	if !waitsForS(t, r2) {
		t.Error("within the grace r2 does not wait for s")
	}
	at(q, kept.Add(HandoffGrace+time.Second))
	if waitsForS(t, r2) {
		t.Error("past the grace r2 still waits for s")
	}
	if v := look(t, r2); v.Place != 0 {
		t.Errorf("past the grace r2 is %d in line, want s's overdue reservation, ahead only by the turn, not counted", v.Place)
	}
	_ = r2.Leave()
}

// A due time far off, or made up, holds the slot no longer than HandoffMax
// after the place was kept.
func TestADueTimeIsCapped(t *testing.T) {
	q := NewQueue(t.TempDir())
	kept := time.Now()
	startBuild(t, q, pull("r", 1, "r1"))
	s := pull("s", 1, "s1")
	s.Due = kept.Add(5 * time.Hour)
	keptAt(t, q, join(t, q, s), kept)
	r2 := join(t, q, pull("r", 2, "r2"))
	at(q, kept.Add(HandoffMax+HandoffSlack+time.Second))
	if waitsForS(t, r2) {
		t.Error("r2 waits for s past the cap")
	}
	_ = r2.Leave()
}

// A tick that defers a job without waiting, Reserve, keeps a place the box
// that built last waits for, as a wait that ran out does.
func TestAPlaceReservedWithoutWaitingIsWaitedFor(t *testing.T) {
	q := NewQueue(t.TempDir())
	startBuild(t, q, pull("r", 1, "r1"))
	reserve(t, q, pull("s", 1, "s1"))
	r2 := join(t, q, pull("r", 2, "r2"))
	if !waitsForS(t, r2) {
		t.Error("r2 does not wait for s's reservation")
	}
	_ = r2.Leave()
}

// A clock stepped back dates a reservation in the future; it is not waited
// for, rather than for the grace and the step.
func TestAReservationFromTheFutureIsNotWaitedFor(t *testing.T) {
	q := NewQueue(t.TempDir())
	startBuild(t, q, pull("r", 1, "r1"))
	keptAt(t, q, join(t, q, pull("s", 1, "s1")), time.Now().Add(time.Hour))
	r2 := join(t, q, pull("r", 2, "r2"))
	if waitsForS(t, r2) {
		t.Error("r2 waits for a reservation dated an hour ahead")
	}
	_ = r2.Leave()
}

// A turn file that is not one kiln wrote names nobody: nobody yields.
func TestAGarbledTurnNamesNobody(t *testing.T) {
	for _, garbage := range []string{"", "zzzzzzzzzzzz", "0123", unkeyed, "../../etc/passwd"} {
		q := NewQueue(t.TempDir())
		startBuild(t, q, pull("r", 1, "r1"))
		if err := os.WriteFile(filepath.Join(q.dir, turnFile), []byte(garbage), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = join(t, q, pull("s", 1, "s1")).Keep()
		r2 := join(t, q, pull("r", 2, "r2"))
		if v := look(t, r2); len(v.Ahead) != 0 {
			t.Errorf("with .turn %q r2 waits behind %v", garbage, v.Ahead)
		}
		_ = r2.Leave()
	}
}

// A build that is not keyed, `kiln run` outside a repository, takes no turn:
// the box that built before it still yields.
func TestAnUnkeyedBuildTakesNoTurn(t *testing.T) {
	q := NewQueue(t.TempDir())
	startBuild(t, q, pull("r", 1, "r1"))
	startBuild(t, q, unkeyedEntry("kiln run"))
	_ = join(t, q, pull("s", 1, "s1")).Keep()
	r2 := join(t, q, pull("r", 2, "r2"))
	if !waitsForS(t, r2) {
		t.Error("after an unkeyed build r no longer yields to s")
	}
	_ = r2.Leave()
}

// The turn is advisory: when it cannot be recorded, the build still leaves
// the line and its repository's reservations still go to the back.
func TestATurnThatCannotBeRecordedStillMovesTheReservations(t *testing.T) {
	q := NewQueue(t.TempDir())
	_ = join(t, q, pull("r", 1, "r1")).Keep()
	_ = join(t, q, pull("r", 2, "r2")).Keep()
	s := join(t, q, pull("s", 1, "s1"))
	if err := os.Mkdir(filepath.Join(q.dir, turnFile), 0o700); err != nil {
		t.Fatal(err)
	}
	r1 := join(t, q, pull("r", 1, "r1"))
	if err := r1.Start(t.Context()); err == nil {
		t.Error("Start said nothing of the turn it could not record")
	}
	r2 := join(t, q, pull("r", 2, "r2"))
	if got := commands(look(t, r2).Ahead); !slices.Equal(got, []string{pull("s", 1, "").Holder}) {
		t.Errorf("r2 waits behind %v, want s: r's reservations were not moved back", got)
	}
	_ = r2.Leave()
	_ = s.Leave()
}
