package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

func join(t *testing.T, q *Queue, e ports.QueueEntry) *Ticket {
	t.Helper()
	tk, err := q.Join(t.Context(), e)
	if err != nil {
		t.Fatalf("Join %s: %v", e.Holder, err)
	}
	return tk.(*Ticket)
}

func unkeyedEntry(holder string) ports.QueueEntry {
	return ports.QueueEntry{Holder: holder}
}

// pull is a pull request head of repo waiting in line.
func pull(repo string, n int, sha string) ports.QueueEntry {
	return ports.QueueEntry{
		Holder: "kiln watch /boxes/" + repo + " pr#" + fmt.Sprint(n), Repo: "org/" + repo,
		Ref: fmt.Sprintf("refs/pull/%d/head", n), SHA: sha, Priority: ports.PriorityChange,
	}
}

func look(t *testing.T, tk *Ticket) ports.QueueView {
	t.Helper()
	v, err := tk.Look(t.Context())
	if err != nil {
		t.Fatalf("Look: %v", err)
	}
	return v
}

// commands reads "pid N (command), running Xs" back to the commands.
func commands(holders []string) []string {
	out := make([]string, 0, len(holders))
	for _, h := range holders {
		_, cmd, _ := strings.Cut(h, "(")
		cmd, _, _ = strings.Cut(cmd, ")")
		out = append(out, cmd)
	}
	return out
}

// diesWhileWaiting is what a killed process leaves: its place, unheld.
func diesWhileWaiting(tk *Ticket) { tk.release() }

func places(t *testing.T, dir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestTheQueueIsFirstComeFirstServed(t *testing.T) {
	q := NewQueue(t.TempDir())
	a := join(t, q, unkeyedEntry("kiln watch /boxes/a"))
	b := join(t, q, unkeyedEntry("kiln watch /boxes/b"))
	c := join(t, q, unkeyedEntry("kiln run /boxes/c"))

	if v := look(t, a); len(v.Ahead) != 0 || v.Place != 0 {
		t.Errorf("the first to join sees %+v", v)
	}
	if got := commands(look(t, c).Ahead); !slices.Equal(got, []string{"kiln watch /boxes/a", "kiln watch /boxes/b"}) {
		t.Errorf("ahead of the third = %v, want a then b", got)
	}

	if err := a.Leave(); err != nil {
		t.Fatal(err)
	}
	if v := look(t, b); len(v.Ahead) != 0 {
		t.Errorf("after the head left, b has %v ahead", v.Ahead)
	}
	if err := a.Leave(); err != nil {
		t.Errorf("second Leave: %v", err)
	}
	// An unkeyed place is not kept: Keep gives it up.
	if err := b.Keep(); err != nil {
		t.Fatal(err)
	}
	_ = c.Leave()
	if left := places(t, q.dir); len(left) != 0 {
		t.Errorf("the line left %v behind", left)
	}
}

// A place belongs to a ref, not to the process waiting in it (#180).
func TestADeferredOrKilledWaiterKeepsItsPlaceWithoutHoldingAnybodyUp(t *testing.T) {
	q := NewQueue(t.TempDir())
	a := join(t, q, pull("a", 1, "aaa"))
	b := join(t, q, pull("b", 2, "bbb"))

	// A's wait runs out; B's process is killed.
	if err := a.Keep(); err != nil {
		t.Fatal(err)
	}
	diesWhileWaiting(b)

	// A newcomer waits behind nobody, but is told the two places ahead.
	c := join(t, q, pull("c", 3, "ccc"))
	if v := look(t, c); len(v.Ahead) != 0 || v.Place != 2 {
		t.Errorf("behind two reservations c sees %+v, want nobody waiting and place 2", v)
	}

	// B restarts and asks again: it is back in its place, ahead of C.
	b2 := join(t, q, pull("b", 2, "bbb"))
	if v := look(t, b2); v.Place != 1 || len(v.Ahead) != 0 {
		t.Errorf("b after a restart sees %+v, want place 1 behind a's reservation", v)
	}
	if got := commands(look(t, c).Ahead); !slices.Equal(got, []string{pull("b", 2, "").Holder}) {
		t.Errorf("c waits behind %v, want the restarted b", got)
	}
	// The ref has one place, not two.
	if n := len(places(t, q.dir)); n != 3 {
		t.Errorf("%d places in line, want 3", n)
	}
	_ = b2.Leave()
	_ = c.Leave()
}

// A newer head of a ref takes over the older one's place; the older one,
// still waiting, sees it was superseded.
func TestANewerHeadSupersedesTheWaitingOneAndTakesItsPlace(t *testing.T) {
	q := NewQueue(t.TempDir())
	stale := join(t, q, pull("a", 1, "old"))
	other := join(t, q, pull("b", 2, "bbb"))
	current := join(t, q, pull("a", 1, "new"))

	if v := look(t, stale); !v.Superseded {
		t.Error("the older head was not told it was superseded")
	}
	if v := look(t, current); v.Superseded || v.Place != 0 || len(v.Ahead) != 0 {
		t.Errorf("the newer head sees %+v, want the old head's place at the front", v)
	}
	if v := look(t, other); v.Place != 1 {
		t.Errorf("b sees %+v, want the newer head of a still ahead of it", v)
	}

	// The superseded waiter leaves; a reservation of the old head is
	// replaced outright.
	_ = stale.Leave()
	_ = current.Keep()
	again := join(t, q, pull("a", 1, "newest"))
	if n := len(places(t, q.dir)); n != 2 {
		t.Errorf("%d places in line, want one per ref", n)
	}
	_ = again.Leave()
	_ = other.Leave()
}

func TestTheDefaultBranchGoesAheadOfPullRequests(t *testing.T) {
	q := NewQueue(t.TempDir())
	pr := join(t, q, pull("a", 1, "aaa"))
	main := join(t, q, ports.QueueEntry{
		Holder: "kiln watch /boxes/b main", Repo: "org/b", Ref: "refs/heads/main",
		SHA: "bbb", Priority: ports.PriorityTrunk,
	})

	if v := look(t, main); v.Place != 0 {
		t.Errorf("the default branch is %d in line, want first", v.Place)
	}
	if got := commands(look(t, pr).Ahead); len(got) != 1 || !strings.Contains(got[0], "main") {
		t.Errorf("the pull request waits behind %v, want main", got)
	}
	_ = pr.Leave()
	_ = main.Leave()
}

// A box with a backlog takes turns: once one of its builds starts, its other
// reservations go behind the boxes already waiting.
func TestStartingABuildSendsTheRepositorysOtherPlacesToTheBack(t *testing.T) {
	q := NewQueue(t.TempDir())
	r1 := join(t, q, pull("r", 1, "r1"))
	r2 := join(t, q, pull("r", 2, "r2"))
	_ = r1.Keep()
	_ = r2.Keep()
	s := join(t, q, pull("s", 1, "s1"))

	// r's first pull request comes back, first in line, and starts.
	r1 = join(t, q, pull("r", 1, "r1"))
	if v := look(t, r1); v.Place != 0 {
		t.Fatalf("r1 is %d in line, want first", v.Place)
	}
	if err := r1.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	// r's second comes back: s, waiting all along, is now ahead of it.
	r2 = join(t, q, pull("r", 2, "r2"))
	if got := commands(look(t, r2).Ahead); !slices.Equal(got, []string{pull("s", 1, "").Holder}) {
		t.Errorf("r2 waits behind %v, want s", got)
	}
	if v := look(t, s); v.Place != 0 {
		t.Errorf("s is %d in line, want first", v.Place)
	}
	_ = r2.Leave()
	_ = s.Leave()
}

func TestAReservationNobodyComesBackForExpires(t *testing.T) {
	q := NewQueue(t.TempDir())
	gone := join(t, q, pull("gone", 1, "aaa"))
	_ = gone.Keep()

	q.now = func() time.Time { return time.Now().Add(ReservationTTL + time.Hour) }
	c := join(t, q, pull("c", 1, "ccc"))
	if v := look(t, c); v.Place != 0 {
		t.Errorf("an expired reservation still counts: %+v", v)
	}
	if n := len(places(t, q.dir)); n != 1 {
		t.Errorf("%d places in line, want the expired one removed", n)
	}
	_ = c.Leave()
}

// An unkeyed place whose process died leaves the line.
func TestAnUnkeyedPlaceWhoseOwnerDiedLeavesTheLine(t *testing.T) {
	dir := t.TempDir()
	q := NewQueue(dir)

	path := filepath.Join(dir, place{priority: 0, number: 1, repo: unkeyed, ref: unkeyed, seq: 1}.String())
	held := make(chan struct{})
	cmd := holderSubprocess(t, path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait(); close(held) }()
	waitUntilHeld(t, path)

	mine := join(t, q, unkeyedEntry("kiln watch /boxes/mine"))
	defer func() { _ = mine.Leave() }()
	if v := look(t, mine); len(v.Ahead) != 1 {
		t.Fatalf("a live process's place was not counted: %+v", v)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-held

	if v := look(t, mine); len(v.Ahead) != 0 || v.Place != 0 {
		t.Errorf("a dead process still holds the line: %+v", v)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the dead place was not removed: %v", err)
	}
}

// The line is numbered by a counter, not the clock: a clock stepped back
// cannot put a newcomer ahead, and a number is not handed out twice.
func TestTheLineIsNumberedByACounterNotTheClock(t *testing.T) {
	dir := t.TempDir()
	q := NewQueue(dir)

	a := join(t, q, unkeyedEntry("kiln watch /boxes/a"))
	first := a.me.String()
	_ = a.Leave()

	q.now = func() time.Time { return time.Now().Add(-time.Hour) } // stepped back
	b := join(t, q, unkeyedEntry("kiln watch /boxes/b"))
	defer func() { _ = b.Leave() }()
	if b.me.String() <= first {
		t.Errorf("place %s after %s: a number was reused or went backwards", b.me, first)
	}

	if err := os.Remove(filepath.Join(dir, seqFile)); err != nil {
		t.Fatal(err)
	}
	c := join(t, q, unkeyedEntry("kiln watch /boxes/c"))
	defer func() { _ = c.Leave() }()
	if got := commands(look(t, c).Ahead); len(got) != 1 || got[0] != "kiln watch /boxes/b" {
		t.Errorf("after the counter was lost, c has %v ahead, want b", got)
	}
}

func TestPlacesJoinedInOneProcessKeepTheirOrder(t *testing.T) {
	q := NewQueue(t.TempDir())
	var tickets []*Ticket
	for i := range 30 {
		tickets = append(tickets, join(t, q, unkeyedEntry(fmt.Sprintf("kiln watch %02d", i))))
	}
	want := make([]string, 0, 29)
	for i := range 29 {
		want = append(want, fmt.Sprintf("kiln watch %02d", i))
	}
	if got := commands(look(t, tickets[len(tickets)-1]).Ahead); !slices.Equal(got, want) {
		t.Errorf("line order %v, want join order", got)
	}
	for _, tk := range tickets {
		_ = tk.Leave()
	}
}

// A stopped process holding the queue's lock delays a join by the caller's
// context, not for ever (#205).
func TestAJoinBehindAWedgedLockEndsWithItsContext(t *testing.T) {
	dir := t.TempDir()
	q := NewQueue(dir)
	_ = join(t, q, unkeyedEntry("make the directory")).Leave()

	wedged, err := os.OpenFile(filepath.Join(dir, seqFile), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wedged.Close() }()
	if err := tryFlock(wedged); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = q.Join(ctx, unkeyedEntry("kiln watch /boxes/late"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Join behind a wedged lock = %v, want the context's deadline", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("Join waited %s", waited)
	}
}
