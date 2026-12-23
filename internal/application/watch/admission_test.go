package watch

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// loadSeries is the machine's load per core, read by read: each PerCore
// returns the next value and the last repeats. It counts the reads so a test
// can say when the build started relative to them.
type loadSeries struct {
	mu     sync.Mutex
	values []float64
	err    error
	reads  int
}

func (l *loadSeries) PerCore() (float64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reads++
	if l.err != nil {
		return 0, l.err
	}
	i := min(l.reads-1, len(l.values)-1)
	return l.values[i], nil
}

func (l *loadSeries) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reads
}

// fakeClock is the admission's clock for a test that asks how long a tick
// waited, not how long the machine took to run it: every wait returns at
// once and moves the clock by exactly its length.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	waited time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.waited += d
	ch := make(chan time.Time, 1)
	ch <- c.now
	return ch
}

func (c *fakeClock) total() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waited
}

// admitting configures the fixture's watcher to hold a build while the load is
// at or above 2 per core, polling fast and giving up after wait.
func admitting(f *fixture, load ports.MachineLoad, wait time.Duration) *bytes.Buffer {
	var logs bytes.Buffer
	f.watcher.Log = obs.NewTo(&logs, "info")
	f.watcher.Admission.Load = load
	f.watcher.Admission.Below = 2
	f.watcher.Admission.LoadWait = wait
	f.watcher.Admission.Poll = time.Millisecond
	return &logs
}

func TestABuildWaitsForTheLoadToDropBeforeItStarts(t *testing.T) {
	f := newFixture(t)
	load := &loadSeries{values: []float64{7, 4, 2.5, 1.2}}
	logs := admitting(f, load, time.Minute)

	readsAtStart := -1
	eng := *f.watcher.Engine
	eng.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		readsAtStart = load.count()
		return nil
	})
	f.watcher.Engine = &eng

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(res.Executed) != 1 || len(res.Deferred) != 0 {
		t.Fatalf("executed %d, deferred %d; want 1 and 0", len(res.Executed), len(res.Deferred))
	}
	// The gate started only after the fourth reading, the first below 2.
	if readsAtStart < 4 {
		t.Errorf("the gate started after %d load reading(s), before the load dropped below the threshold", readsAtStart)
	}
	// An unattended box that sits quiet must say why, before it waits and
	// when it stops waiting.
	for _, want := range []string{"waiting for the machine load to drop", "machine load dropped"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("box log lacks %q:\n%s", want, logs.String())
		}
	}
}

func TestALoadThatStaysHighDefersTheBuildToTheNextTick(t *testing.T) {
	f := newFixture(t)
	f.alreadyWatching(t)
	f.upstream.Tag("v1.0.0") // two jobs: the branch and the tag
	slots := &fakeSlots{free: 1}
	f.watcher.Admission.Slots = slots
	load := &loadSeries{values: []float64{5}}
	const bound = 20 * time.Millisecond
	logs := admitting(f, load, bound)
	// The tick's git work takes what the machine gives it; only the time the
	// admission waits is the code's, so that is what is measured.
	clock := &fakeClock{now: time.Unix(0, 0)}
	f.watcher.Admission.Clock = clock

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatalf("a loaded machine must not fail the tick: %v", err)
	}
	if len(res.Executed) != 0 || len(res.Deferred) != 2 {
		t.Fatalf("executed %d, deferred %d; want 0 and 2", len(res.Executed), len(res.Deferred))
	}
	if res.Failures() != 0 {
		t.Errorf("a deferral counted as %d failure(s)", res.Failures())
	}
	// The second job does not sit through the whole bound again behind a
	// machine already known to be loaded: one wait per tick, not one per job.
	if strings.Count(logs.String(), "waiting for the machine load to drop") != 1 {
		t.Errorf("want one wait in the tick:\n%s", logs.String())
	}
	if waited := clock.total(); waited < bound || waited >= 2*bound {
		t.Errorf("the tick waited %s for the load; want one wait of the %s bound", waited, bound)
	}
	if !strings.Contains(logs.String(), "deferring to the next tick: machine load") {
		t.Errorf("box log does not say the build was deferred for load:\n%s", logs.String())
	}
	if slots.held != 0 {
		t.Errorf("%d slot(s) still held after a deferral", slots.held)
	}

	// Nothing in the ledger: a loaded machine says nothing about the commit.
	runs, err := f.store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Errorf("ledger has %d run(s) for deferred jobs", len(runs))
	}

	// The next tick on a quiet machine builds both.
	f.watcher.Admission.Load = &loadSeries{values: []float64{0.4}}
	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(res.Executed) != 2 {
		t.Errorf("executed %d on a quiet machine, want 2", len(res.Executed))
	}
}

func TestTheLoadWaitDoesNotHoldTheBuildSlot(t *testing.T) {
	f := newFixture(t)
	slots := &fakeSlots{free: 1}
	f.watcher.Admission.Slots = slots
	heldWhileWaiting := []int{}
	load := ports.MachineLoad(loadFunc(func() (float64, error) {
		heldWhileWaiting = append(heldWhileWaiting, slots.held)
		if len(heldWhileWaiting) < 3 {
			return 6, nil
		}
		return 1, nil
	}))
	admitting(f, load, time.Minute)

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(res.Executed) != 1 {
		t.Fatalf("executed %d, want 1 once the load dropped", len(res.Executed))
	}
	// A box waiting for the load holds no slot: with the slot in hand it
	// starved fourteen other boxes for 2h29m (#182). Its place in the queue
	// is what keeps the turn, not the slot.
	for i, n := range heldWhileWaiting {
		if n != 0 {
			t.Errorf("load reading %d taken holding %d slot(s), want 0", i, n)
		}
	}
}

func TestACancelledWaitEndsTheTickWithoutRecordingAnything(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads := 0
	// The operator stops the box while it waits: the second reading cancels,
	// so the cancellation can only land inside the load wait.
	admitting(f, loadFunc(func() (float64, error) {
		reads++
		if reads == 2 {
			cancel()
		}
		return 9, nil
	}), time.Hour)

	_, err := f.watcher.Once(ctx, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Once: %v, want the context's error", err)
	}
	if reads < 2 {
		t.Fatalf("read the load %d time(s); the wait never began", reads)
	}
	runs, err := f.store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Errorf("ledger has %d run(s) after a cancelled wait", len(runs))
	}
}

func TestOnlyALoadAtTheThresholdHoldsABuild(t *testing.T) {
	cases := map[string]struct {
		load      ports.MachineLoad
		threshold float64
	}{
		"a quiet machine":       {load: &loadSeries{values: []float64{0.3}}, threshold: 2},
		"just below":            {load: &loadSeries{values: []float64{1.99}}, threshold: 2},
		"an unreadable load":    {load: &loadSeries{err: errors.New("no sysctl")}, threshold: 2},
		"admission turned off":  {load: &loadSeries{values: []float64{9}}, threshold: 0},
		"no probe on this host": {load: nil, threshold: 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			logs := admitting(f, tc.load, time.Hour)
			f.watcher.Admission.Below = tc.threshold

			res, err := f.watcher.Once(t.Context(), false)
			if err != nil {
				t.Fatalf("Once: %v", err)
			}
			if len(res.Executed) != 1 || len(res.Deferred) != 0 {
				t.Fatalf("executed %d, deferred %d; want 1 and 0", len(res.Executed), len(res.Deferred))
			}
			if strings.Contains(logs.String(), "waiting for the machine load") {
				t.Errorf("waited where it should have started:\n%s", logs.String())
			}
		})
	}
}

func TestAZeroWaitDefersAtOnce(t *testing.T) {
	f := newFixture(t)
	load := &loadSeries{values: []float64{4}}
	admitting(f, load, 0)

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(res.Deferred) != 1 {
		t.Fatalf("deferred %d, want 1", len(res.Deferred))
	}
	if n := load.count(); n != 1 {
		t.Errorf("read the load %d times, want 1: a zero wait does not poll", n)
	}
}

// loadFunc adapts a function to ports.MachineLoad.
type loadFunc func() (float64, error)

func (f loadFunc) PerCore() (float64, error) { return f() }
