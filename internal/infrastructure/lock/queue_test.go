package lock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// pull is a pull request head of repo waiting in line, the newest revision
// of its ref whoever asks: it supersedes any other revision in line.
func pull(repo string, n int, sha string) ports.QueueEntry {
	return ports.QueueEntry{
		Holder: "kiln watch /boxes/" + repo + " pr#" + fmt.Sprint(n), Repo: "org/" + repo,
		Ref: fmt.Sprintf("refs/pull/%d/head", n), SHA: sha, Priority: ports.PriorityChange,
		Supersedes: func(string) bool { return true },
	}
}

// stalePull is a pull request head older than any other revision of its ref.
func stalePull(repo string, n int, sha string) ports.QueueEntry {
	e := pull(repo, n, sha)
	e.Supersedes = func(string) bool { return false }
	return e
}

func reserve(t *testing.T, q *Queue, e ports.QueueEntry) int {
	t.Helper()
	n, err := q.Reserve(t.Context(), e)
	if err != nil {
		t.Fatalf("Reserve %s: %v", e.Holder, err)
	}
	return n
}

// held reports whether a process holds the ticket's place.
func held(t *testing.T, tk *Ticket) bool {
	t.Helper()
	h, _, err := tk.q.probe(tk.me.String())
	if err != nil {
		t.Fatal(err)
	}
	return h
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

// The same revision asking again never displaces itself: a second checkout
// of the repository reserving, or waiting for, the revision a build already
// waits for leaves that build waiting (#209 review).
func TestTheSameRevisionAskingAgainDoesNotSupersedeIt(t *testing.T) {
	q := NewQueue(t.TempDir())
	waiting := join(t, q, pull("a", 5, "x"))

	if n := reserve(t, q, pull("a", 5, "x")); n != 0 {
		t.Errorf("the reservation is %d in line, want the waiting build's place", n)
	}
	if v := look(t, waiting); v.Superseded {
		t.Fatal("a reservation of the same revision superseded the build waiting for it")
	}
	twin := join(t, q, pull("a", 5, "x"))
	if v := look(t, waiting); v.Superseded {
		t.Error("a second wait for the same revision superseded the first")
	}
	if v := look(t, twin); v.Superseded {
		t.Error("the second wait for the same revision was superseded")
	}
	_ = twin.Leave()
	_ = waiting.Leave()
}

// A tick that only reserves never takes the place of a build waiting for the
// ref: that build is the one that starts. Once nobody waits, the newer
// revision's reservation takes the place over.
func TestAReservationNeverSupersedesABuildWaitingInLine(t *testing.T) {
	q := NewQueue(t.TempDir())
	other := join(t, q, pull("b", 1, "b1"))
	waiting := join(t, q, pull("a", 5, "x"))

	if n := reserve(t, q, pull("a", 5, "y")); n != 1 {
		t.Errorf("the reservation is %d in line, want the ref's place behind b", n)
	}
	if v := look(t, waiting); v.Superseded {
		t.Fatal("a reservation superseded the build waiting in line")
	}
	if n := len(places(t, q.dir)); n != 2 {
		t.Errorf("%d places in line, want one per ref", n)
	}

	// The waiting build is deferred: now the newer revision takes over.
	_ = waiting.Keep()
	if n := reserve(t, q, pull("a", 5, "y")); n != 1 {
		t.Errorf("the newer revision is %d in line, want the ref's place", n)
	}
	if got := places(t, q.dir); len(got) != 2 {
		t.Errorf("places in line %v, want the old revision's reservation replaced", got)
	}
	_ = other.Leave()
}

// A revision older than the one in line yields to it, whether it comes to
// wait or to reserve, and whether the newer one waits or is reserved (#209
// review): a box that fetched before a push, or a run of an older --sha,
// does not take the place of the ref's head.
func TestAnOlderRevisionYieldsToTheNewerOneInLine(t *testing.T) {
	q := NewQueue(t.TempDir())
	current := join(t, q, pull("a", 5, "new"))

	if _, err := q.Join(t.Context(), stalePull("a", 5, "old")); !errors.Is(err, ports.ErrSuperseded) {
		t.Fatalf("an older revision joining = %v, want ErrSuperseded", err)
	}
	if _, err := q.Reserve(t.Context(), stalePull("a", 5, "old")); !errors.Is(err, ports.ErrSuperseded) {
		t.Fatalf("an older revision reserving = %v, want ErrSuperseded", err)
	}
	if v := look(t, current); v.Superseded {
		t.Fatal("an older revision superseded the newer one")
	}

	_ = current.Keep()
	if _, err := q.Join(t.Context(), stalePull("a", 5, "old")); !errors.Is(err, ports.ErrSuperseded) {
		t.Fatalf("an older revision joining a reserved ref = %v, want ErrSuperseded", err)
	}
	if got := places(t, q.dir); len(got) != 1 {
		t.Errorf("places in line %v, want the newer revision's reservation alone", got)
	}
	// A revision no newer than the one in line, but no older either, with
	// no judgment at all, yields too.
	none := pull("a", 5, "other")
	none.Supersedes = nil
	if _, err := q.Join(t.Context(), none); !errors.Is(err, ports.ErrSuperseded) {
		t.Errorf("a revision that cannot say it is newer = %v, want ErrSuperseded", err)
	}
}

// A real process killed while it waits leaves its place as a reservation:
// nobody waits behind it, and its ref takes it up again at the front.
func TestAProcessKilledInItsPlaceLeavesAReservation(t *testing.T) {
	dir := t.TempDir()
	q := NewQueue(dir)
	cmd := exec.Command(os.Args[0], "-test.run=TestSubprocessLockHelper")
	cmd.Env = append(os.Environ(), "KILN_LOCK_HELPER=join", "KILN_LOCK_PATH="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	defer func() { _ = cmd.Process.Kill(); <-exited }()

	behind := waitForAPlaceHeldBySomeoneElse(t, q)
	if v := look(t, behind); len(v.Ahead) != 1 {
		t.Fatalf("the live process's place was not counted: %+v", v)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-exited

	if v := look(t, behind); len(v.Ahead) != 0 || v.Place != 1 {
		t.Errorf("behind a killed process's place: %+v, want nobody waiting and its reservation counted", v)
	}
	back := join(t, q, pull("dead", 1, "d1"))
	if v := look(t, back); v.Place != 0 || v.Superseded {
		t.Errorf("the ref coming back sees %+v, want its place at the front", v)
	}
	_ = back.Leave()
	_ = behind.Leave()
}

// waitForAPlaceHeldBySomeoneElse joins behind the helper process once its
// place is in line.
func waitForAPlaceHeldBySomeoneElse(t *testing.T, q *Queue) *Ticket {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if len(places(t, q.dir)) == 1 {
			return join(t, q, pull("alive", 1, "a1"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the helper process never took its place")
	return nil
}

// helperJoin is the helper process's body in join mode: it waits in a place
// until it is killed.
func helperJoin(t *testing.T, dir string) {
	t.Helper()
	if _, err := NewQueue(dir).Join(context.Background(), pull("dead", 1, "d1")); err != nil {
		t.Fatalf("join: %v", err)
	}
	time.Sleep(10 * time.Minute)
}

// The waits a caller does not bound are bounded all the same: a stopped
// process holding the queue's lock fails a join, a look and a start within
// the queue's bound, not never (#209 review of #205).
func TestEveryQueueOperationBehindAWedgedLockIsBounded(t *testing.T) {
	dir := t.TempDir()
	q := NewQueue(dir)
	q.lockWait = 30 * time.Millisecond
	tk := join(t, q, pull("a", 1, "a1"))
	kept := join(t, q, pull("b", 1, "b1"))
	left := join(t, q, pull("c", 1, "c1"))
	wedge(t, dir)

	start := time.Now()
	if _, err := q.Join(context.Background(), pull("d", 1, "d1")); err == nil {
		t.Error("Join behind a wedged lock succeeded")
	}
	if _, err := tk.Look(context.Background()); err == nil {
		t.Error("Look behind a wedged lock succeeded")
	}
	if err := tk.Start(context.Background()); err == nil {
		t.Error("Start behind a wedged lock succeeded")
	}
	if err := kept.Keep(); err == nil {
		t.Error("Keep behind a wedged lock succeeded")
	}
	if err := left.Leave(); err == nil {
		t.Error("Leave behind a wedged lock succeeded")
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("the operations waited %s", waited)
	}
	// Each still stopped waiting in its place: none shows as a live waiter.
	for _, x := range []*Ticket{tk, kept, left} {
		if x.file != nil || held(t, x) {
			t.Errorf("%s is still held", x.me)
		}
	}
}

// wedge holds the queue's lock the way a stopped process would.
func wedge(t *testing.T, dir string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, seqFile), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := tryFlock(f); err != nil {
		t.Fatal(err)
	}
}

// Places are named so the release before them (#197), whose places are bare
// numbers and which counts every name sorting before its own as ahead and
// removes those nobody holds, never sees them: a box not yet upgraded
// cannot delete a reservation it does not understand. Its own places still
// count for the boxes that are.
func TestPlacesOfTheReleaseBeforeStillCountAndNeverSeeTheNewOnes(t *testing.T) {
	dir := t.TempDir()
	q := NewQueue(dir)
	mine := join(t, q, pull("a", 1, "a1"))
	defer func() { _ = mine.Leave() }()
	if name := mine.me.String(); name <= strings.Repeat("9", 20) {
		t.Errorf("place %q sorts among the old release's numbers", name)
	}

	// An old box waits, in the old format, with a number from the shared
	// counter.
	old, err := TryAcquire(filepath.Join(dir, fmt.Sprintf("%020d", 1)), "kiln watch /boxes/old")
	if err != nil {
		t.Fatal(err)
	}
	newcomer := join(t, q, pull("b", 1, "b1"))
	defer func() { _ = newcomer.Leave() }()
	if got := commands(look(t, newcomer).Ahead); !slices.Contains(got, "kiln watch /boxes/old") {
		t.Errorf("an old box's waiting place is not counted: ahead %v", got)
	}
	_ = old.Release()
	if v := look(t, newcomer); slices.Contains(commands(v.Ahead), "kiln watch /boxes/old") {
		t.Errorf("an old box's dead place still counts: %+v", v)
	}
}

// Every file the queue opens, renames or removes is named by validName: a
// place, a place of the release before, a place being made or the counter,
// and nothing that could reach outside the queue's directory.
func TestOnlyTheQueuesOwnNamesAreFilesInIt(t *testing.T) {
	keyed := place{priority: 1, number: 7, repo: hash12("org/a"), ref: hash12("org/a\x00main"), seq: 9}
	cases := []struct {
		name string
		want bool
	}{
		{keyed.String(), true},
		{place{number: 3, repo: unkeyed, ref: unkeyed, seq: 3}.String(), true},
		{place{number: 3, legacy: true}.String(), true},
		{joinPrefix + "42", true},
		{seqFile, true},
		{turnFile, true},
		{".turn2", false},
		{"", false},
		{".", false},
		{"..", false},
		{"../x", false},
		{"a/b", false},
		{"/etc/passwd", false},
		{"../" + keyed.String(), false},
		{keyed.String() + "/x", false},
		{"q1-00000000000000000007-ORG000000000-000000000000-00000000000000000009", false},
		{"q1-7-" + keyed.repo + "-" + keyed.ref + "-9", false},
		{"x1-00000000000000000007-" + keyed.repo + "-" + keyed.ref + "-00000000000000000009", false},
		{"0000000000000000000", false},
		{".join-", false},
		{".join-../x", false},
		{".seq2", false},
	}
	for _, c := range cases {
		if got := validName(c.name); got != c.want {
			t.Errorf("validName(%q) = %v, want %v", c.name, got, c.want)
		}
	}

	q := NewQueue(t.TempDir())
	if _, err := q.path("../x"); err == nil {
		t.Error("the queue made a path of ../x")
	}
	if p, err := q.path(keyed.String()); err != nil || filepath.Dir(p) != q.dir {
		t.Errorf("path(%s) = %q, %v; want a file in %s", keyed, p, err, q.dir)
	}
}

// #203: a head that keeps failing for the box's reasons waits behind fresh
// pull requests, even ones that joined after it, and is never dropped.
func TestAFailingHeadWaitsBehindFreshPullRequests(t *testing.T) {
	q := NewQueue(t.TempDir())
	failing := pull("a", 1, "aaa")
	failing.Priority = ports.PriorityRetry
	old := join(t, q, failing)
	fresh := join(t, q, pull("b", 2, "bbb"))

	if v := look(t, fresh); v.Place != 0 {
		t.Errorf("the fresh pull request is %d in line, want first", v.Place)
	}
	if v := look(t, old); v.Place != 1 {
		t.Errorf("the failing head is %d in line, want behind the fresh one", v.Place)
	}
	_ = fresh.Leave()
	if v := look(t, old); v.Place != 0 {
		t.Errorf("with nothing fresh waiting the failing head is %d in line, want first", v.Place)
	}
	_ = old.Leave()
}
