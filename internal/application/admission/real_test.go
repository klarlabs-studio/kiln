package admission

import (
	"context"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// The #182 acceptance again, on the real flock slots and the real file
// queue the boxes share, rather than the in-memory machine: three builds,
// one slot, a loaded machine. No slot is held while the load keeps a build
// waiting, the build that arrives during the wait does not jump the line,
// and once the load drops they start in the order they asked.
func TestOnTheRealLocksBuildsRunInRequestOrderAndHoldNoSlotWhileLoaded(t *testing.T) {
	dir := t.TempDir()
	slots := &countedSlots{inner: lock.NewSlots(dir, 1)}
	queueDir := lock.QueueDirFor(dir)
	var load atomicLoad
	load.set(6)
	g := Gate{
		Slots: slots, Queue: lock.NewQueue(queueDir),
		Load: loadFunc(func() (float64, error) {
			l := load.get()
			if l >= 2 && slots.held.Load() > 0 {
				slots.heldAtHighLoad.Add(1)
			}
			return l, nil
		}),
		Below: 2, LoadWait: time.Minute, SlotWait: time.Minute, Poll: time.Millisecond,
	}
	inLine := func(n int) func() bool {
		return func() bool { return tickets(t, queueDir) == n }
	}

	release := closed()
	a := build(t.Context(), g, "box-a", release)
	eventually(t, "box-a to queue", inLine(1))
	b := build(t.Context(), g, "box-b", release)
	eventually(t, "box-b to queue", inLine(2))
	time.Sleep(20 * time.Millisecond)
	c := build(t.Context(), g, "box-c", release)
	eventually(t, "box-c to queue", inLine(3))

	if got := slots.order(); len(got) != 0 {
		t.Fatalf("started %v on a loaded machine", got)
	}
	load.set(0.5)
	for name, done := range map[string]<-chan error{"a": a, "b": b, "c": c} {
		if err := <-done; err != nil {
			t.Fatalf("box-%s: %v", name, err)
		}
	}

	if got, want := slots.order(), []string{"box-a", "box-b", "box-c"}; !slices.Equal(got, want) {
		t.Errorf("started in order %v, want the request order %v", got, want)
	}
	if n := slots.heldAtHighLoad.Load(); n != 0 {
		t.Errorf("a slot was held at %d load reading(s) that kept a build waiting", n)
	}
	if n := tickets(t, queueDir); n != 0 {
		t.Errorf("%d ticket(s) left in the line", n)
	}
}

// tickets counts the builds in the line in dir.
func tickets(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			n++
		}
	}
	return n
}

// countedSlots wraps the real slots to record who started and how many
// slots are held.
type countedSlots struct {
	inner          ports.BuildSlots
	held           atomic.Int32
	heldAtHighLoad atomic.Int32
	mu             sync.Mutex
	started        []string
}

func (s *countedSlots) TryAcquire(holder string) (ports.BuildSlot, error) {
	slot, err := s.inner.TryAcquire(holder)
	if err != nil {
		return nil, err
	}
	s.held.Add(1)
	s.mu.Lock()
	s.started = append(s.started, holder)
	s.mu.Unlock()
	return countedSlot{slot: slot, s: s}, nil
}

func (s *countedSlots) Probe() error { return s.inner.Probe() }

func (s *countedSlots) order() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.started)
}

type countedSlot struct {
	slot ports.BuildSlot
	s    *countedSlots
}

func (c countedSlot) Release() error {
	c.s.held.Add(-1)
	return c.slot.Release()
}

type atomicLoad struct{ bits atomic.Uint64 }

func (l *atomicLoad) set(f float64) { l.bits.Store(math.Float64bits(f)) }
func (l *atomicLoad) get() float64  { return math.Float64frombits(l.bits.Load()) }

func keyedEntry(repo string) ports.QueueEntry {
	return ports.QueueEntry{
		Holder: "kiln watch /boxes/" + repo, Repo: "org/" + repo, Ref: "refs/pull/1/head",
		SHA: repo + "-sha", Priority: ports.PriorityChange,
	}
}

func deferral(t *testing.T, err error) *Deferral {
	t.Helper()
	var d *Deferral
	if !errors.As(err, &d) {
		t.Fatalf("err = %v, want a *Deferral", err)
	}
	return d
}

// A keyed build whose wait runs out, or whose box is stopped while it waits,
// keeps its place for its next attempt (#180).
func TestOnTheRealLocksADeferredOrStoppedBuildKeepsItsPlace(t *testing.T) {
	dir := t.TempDir()
	outside, err := lock.NewSlots(dir, 1).TryAcquire("kiln run /elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outside.Release() }()
	g := Gate{
		Slots: lock.NewSlots(dir, 1), Queue: lock.NewQueue(lock.QueueDirFor(dir)),
		SlotWait: 10 * time.Millisecond, Poll: time.Millisecond,
	}

	_, err = g.Admit(t.Context(), keyedEntry("a"))
	if d := deferral(t, err); !d.Kept || d.Place != 0 || !errors.Is(err, ports.ErrNoBuildSlot) {
		t.Errorf("a: %+v, want kept, first in line, no slot", d)
	}

	// B's box is stopped while it waits.
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	long := g
	long.SlotWait = time.Minute
	if _, err := long.Admit(ctx, keyedEntry("b")); !errors.Is(err, context.Canceled) {
		t.Fatalf("b: %v, want context.Canceled", err)
	}

	// Both come back in their places; a newcomer is behind them.
	for i, repo := range []string{"a", "b", "c"} {
		_, err := g.Admit(t.Context(), keyedEntry(repo))
		if d := deferral(t, err); d.Place != i {
			t.Errorf("%s is %d in line, want %d", repo, d.Place, i)
		}
	}

	// An unkeyed build keeps nothing.
	_, err = g.Admit(t.Context(), ports.QueueEntry{Holder: "kiln run"})
	if d := deferral(t, err); d.Kept {
		t.Errorf("an unkeyed build kept a place: %+v", d)
	}
}
