package watch

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/admission"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// sharedRunner is one machine with one build slot, its real flock slots and
// real queue in a temporary directory, and a record of the builds run on it.
type sharedRunner struct {
	dir     string
	running atomic.Int32
	most    atomic.Int32
	mu      sync.Mutex
	built   []string
}

func newSharedRunner(t *testing.T) *sharedRunner {
	t.Helper()
	return &sharedRunner{dir: t.TempDir()}
}

// gate is the admission every watcher on the runner shares, giving up after
// wait.
func (r *sharedRunner) gate(wait time.Duration) admission.Gate {
	return admission.Gate{
		Slots:    lock.NewSlots(r.dir, 1),
		Queue:    lock.NewQueue(lock.QueueDirFor(r.dir)),
		SlotWait: wait,
		LoadWait: wait,
		Poll:     time.Millisecond,
	}
}

func (r *sharedRunner) order() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.built...)
}

// watcher is an independent repository's box on the runner: its own
// checkout, ledger and engine, recording each build it starts.
func (r *sharedRunner) watcher(t *testing.T, repo string) (*fixture, *syncLog) {
	t.Helper()
	return r.box(t, repo, newFixture(t))
}

// checkout is another box of upstream's repository, org/same, on the
// runner: its own clone, ledger and engine.
func (r *sharedRunner) checkout(t *testing.T, upstream *gittest.Repo) (*fixture, *syncLog) {
	t.Helper()
	return r.box(t, "org/same", newFixtureOf(t, upstream))
}

func (r *sharedRunner) box(t *testing.T, repo string, f *fixture) (*fixture, *syncLog) {
	t.Helper()
	f.watcher.Repo = repo
	logs := &syncLog{}
	f.watcher.Log = obs.NewTo(logs, "info")
	eng := *f.watcher.Engine
	eng.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		n := r.running.Add(1)
		defer r.running.Add(-1)
		for {
			m := r.most.Load()
			if n <= m || r.most.CompareAndSwap(m, n) {
				break
			}
		}
		r.mu.Lock()
		r.built = append(r.built, repo)
		r.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		return nil
	})
	f.watcher.Engine = &eng
	return f, logs
}

// syncLog is a box log a test can read while the box writes it.
type syncLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func tickWith(t *testing.T, f *fixture, gate admission.Gate) Result {
	t.Helper()
	f.watcher.Admission = gate
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatalf("%s: Once: %v", f.watcher.Repo, err)
	}
	return res
}

func placeOf(t *testing.T, res Result) int {
	t.Helper()
	if len(res.Queued) != 1 {
		t.Fatalf("queued %d jobs, want 1 kept in line: %+v", len(res.Queued), res)
	}
	return res.Queued[0].Place
}

// The acceptance of #180: one slot, three independent watchers.
func TestADeferredRevisionKeepsItsPlaceAcrossTicksAndGetsTheSlot(t *testing.T) {
	r := newSharedRunner(t)
	a, alog := r.watcher(t, "org/a")
	b, _ := r.watcher(t, "org/b")
	c, clog := r.watcher(t, "org/c")

	// Something else is building: the only slot is taken.
	outside, err := lock.NewSlots(r.dir, 1).TryAcquire("kiln run /elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	short := r.gate(20 * time.Millisecond)

	// A and B wait their bound and are deferred, each keeping its place.
	if p := placeOf(t, tickWith(t, a, short)); p != 0 {
		t.Errorf("a is %d in line, want first", p)
	}
	if p := placeOf(t, tickWith(t, b, short)); p != 1 {
		t.Errorf("b is %d in line, want second", p)
	}

	// The next ticks are restarts: the processes' locks are gone, the
	// places are not. Neither goes to the back.
	if p := placeOf(t, tickWith(t, b, short)); p != 1 {
		t.Errorf("after a restart b is %d in line, want still behind a", p)
	}
	if p := placeOf(t, tickWith(t, a, short)); p != 0 {
		t.Errorf("after a restart a is %d in line, want still first", p)
	}
	if got := r.order(); len(got) != 0 {
		t.Fatalf("built %v while the slot was taken", got)
	}

	// A waits again; a new watcher, C, arrives at the handoff.
	long := r.gate(time.Minute)
	var wg sync.WaitGroup
	tick := func(f *fixture) {
		defer wg.Done()
		tickWith(t, f, long)
	}
	// a's log already says it waited, from the ticks before: wait for this
	// tick's line, or c can join while a is still fetching.
	said := strings.Count(alog.String(), "waiting for a build slot")
	wg.Add(1)
	go tick(a)
	waitForLogCount(t, alog, "waiting for a build slot", said+1)
	wg.Add(1)
	go tick(c)
	waitForLog(t, clog, "waiting for a build slot")
	// The invariant itself, before the slot is freed (#223): C, arriving
	// while A waits in its kept place, sees exactly A ahead of it. B kept
	// its place too, but nobody waits in it, so it holds nobody up. Checked
	// here, from C's own view of the line, rather than only from the order
	// the builds ran in, so a failure says which part of the line was wrong.
	if line := logLine(clog, "waiting for a build slot"); !strings.Contains(line, `"queued_ahead":1,`) {
		_ = outside.Release()
		wg.Wait()
		t.Fatalf("c, joining behind a's kept place, does not see exactly a ahead: %q\na's log:\n%s\nc's log:\n%s",
			line, alog.String(), clog.String())
	}
	_ = outside.Release()
	wg.Wait()

	// A, first in line, built first. B kept its place but was not waiting,
	// and a place nobody is waiting in holds nobody up: C built next.
	if got := r.order(); len(got) != 2 || got[0] != "org/a" || got[1] != "org/c" {
		t.Errorf("built %v, want org/a then org/c\na's log:\n%s\nc's log:\n%s", got, alog.String(), clog.String())
	}

	// B comes back and builds.
	if res := tickWith(t, b, long); len(res.Executed) != 1 {
		t.Errorf("b executed %d on its next tick, want 1", len(res.Executed))
	}
	if n := r.most.Load(); n != 1 {
		t.Errorf("%d builds held the one slot at once", n)
	}
}

// Admission still applies to a revision with a place: on a loaded machine it
// keeps its place and does not start.
func TestAPlaceInLineDoesNotBypassTheLoad(t *testing.T) {
	r := newSharedRunner(t)
	a, _ := r.watcher(t, "org/a")
	gate := r.gate(20 * time.Millisecond)
	gate.Load = loadFunc(func() (float64, error) { return 9, nil })
	gate.Below = 2

	res := tickWith(t, a, gate)
	if len(res.Executed) != 0 || placeOf(t, res) != 0 {
		t.Errorf("on a loaded machine: executed %d, queued %+v", len(res.Executed), res.Queued)
	}
}

// Two boxes watching the same repository (two checkouts of it) wait for the
// same branch at different heads. The older head is not built: the newer
// one takes its place in line.
func TestAStaleHeadWaitingInLineIsSuperseded(t *testing.T) {
	r := newSharedRunner(t)
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	old, oldLog := r.checkout(t, upstream)
	cur, curLog := r.checkout(t, upstream)

	outside, err := lock.NewSlots(r.dir, 1).TryAcquire("kiln run /elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	long := r.gate(time.Minute)

	// The old box fetched the first head and waits for it; then the
	// branch moves on, and the other box fetches the second.
	var oldRes Result
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		oldRes = tickWith(t, old, long)
	}()
	waitForLog(t, oldLog, "waiting for a build slot")
	upstream.Commit("second", "app.txt", "two\n")
	wg.Add(1)
	go func() {
		defer wg.Done()
		tickWith(t, cur, long)
	}()
	waitForLog(t, curLog, "waiting for a build slot")
	waitForLog(t, oldLog, "superseded")
	_ = outside.Release()
	wg.Wait()

	if len(oldRes.Superseded) != 1 || len(oldRes.Executed) != 0 {
		t.Errorf("the stale head: superseded %d, executed %d; want 1 and 0",
			len(oldRes.Superseded), len(oldRes.Executed))
	}
	if got := r.order(); len(got) != 1 {
		t.Errorf("built %v, want only the current head", got)
	}
	// Nothing recorded for the stale head: it was not judged.
	if runs, _ := old.store.List(); len(runs) != 0 {
		t.Errorf("ledger has %d run(s) for a superseded head", len(runs))
	}
}

// Two checkouts of a repository at the same head: the second box asking for
// the revision the first already waits for does not supersede it, and both
// build in turn, one at a time (#209 review).
func TestTheSameHeadFromTwoCheckoutsSupersedesNeither(t *testing.T) {
	r := newSharedRunner(t)
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	one, oneLog := r.checkout(t, upstream)
	two, twoLog := r.checkout(t, upstream)

	outside, err := lock.NewSlots(r.dir, 1).TryAcquire("kiln run /elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	long := r.gate(time.Minute)
	results := make([]Result, 2)
	var wg sync.WaitGroup
	for i, f := range []*fixture{one, two} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = tickWith(t, f, long)
		}()
		waitForLog(t, []*syncLog{oneLog, twoLog}[i], "waiting for a build slot")
	}
	time.Sleep(20 * time.Millisecond) // several looks each
	_ = outside.Release()
	wg.Wait()

	for i, res := range results {
		if len(res.Superseded) != 0 || len(res.Executed) != 1 {
			t.Errorf("box %d: superseded %d, executed %d; want 0 and 1",
				i+1, len(res.Superseded), len(res.Executed))
		}
	}
	if n := r.most.Load(); n != 1 {
		t.Errorf("%d builds held the one slot at once", n)
	}
}

// The handoff itself: the slot is released and, in the same instant, a new
// box arrives and looks before the build waiting has looked again. The new
// box finds the waiting build ahead of it and does not take the slot.
func TestABoxArrivingAtTheReleaseDoesNotTakeTheSlotFromTheOneWaiting(t *testing.T) {
	r := newSharedRunner(t)
	a, alog := r.watcher(t, "org/a")
	c, _ := r.watcher(t, "org/c")

	outside, err := lock.NewSlots(r.dir, 1).TryAcquire("kiln run /elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	// A looks rarely, so C, arriving at the release, looks first.
	slow := r.gate(time.Minute)
	slow.Poll = 300 * time.Millisecond
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tickWith(t, a, slow)
	}()
	waitForLog(t, alog, "waiting for a build slot")

	_ = outside.Release()
	tickWith(t, c, r.gate(time.Minute))
	wg.Wait()

	if got := r.order(); len(got) != 2 || got[0] != "org/a" || got[1] != "org/c" {
		t.Errorf("built %v, want org/a, which was waiting, before org/c", got)
	}
	if n := r.most.Load(); n != 1 {
		t.Errorf("%d builds held the one slot at once", n)
	}
}

func waitForLog(t *testing.T, l *syncLog, want string) {
	t.Helper()
	waitForLogCount(t, l, want, 1)
}

// logLine is the last line of l that says want, or "".
func logLine(l *syncLog, want string) string {
	found := ""
	for line := range strings.SplitSeq(l.String(), "\n") {
		if strings.Contains(line, want) {
			found = line
		}
	}
	return found
}

// waitForLogCount waits until l says want at least n times.
func waitForLogCount(t *testing.T, l *syncLog, want string, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for strings.Count(l.String(), want) < n {
		if time.Now().After(deadline) {
			t.Fatalf("the log never said %q:\n%s", want, l.String())
		}
		time.Sleep(time.Millisecond)
	}
}
