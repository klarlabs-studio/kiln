package admission

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// settling is a machine whose other build took its slot moments ago: the
// first fresh asks see that start, the later ones see it settled.
type settling struct {
	*machine
	fresh, asked int
}

func (s *settling) StartedWithin(ports.BuildSlot, time.Duration, time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	return s.asked <= s.fresh
}

// #414: two builds that start seconds apart both read the load from before
// either. A build that gets its slot while another took one moments ago
// gives it back and starts only once that start has settled.
func TestASecondStartWaitsUntilTheFirstShowsInTheLoad(t *testing.T) {
	m := newMachine(0.5)
	m.free = 2
	other, _ := m.TryAcquire("kiln watch /boxes/other")
	defer func() { _ = other.Release() }()
	s := &settling{machine: m, fresh: 2}
	g := m.gate(nil)
	g.Slots = s

	slot, err := g.Admit(t.Context(), entry("box-b"))
	if err != nil {
		t.Fatalf("not admitted once the start settled: %v", err)
	}
	defer func() { _ = slot.Release() }()
	if n := len(slices.DeleteFunc(m.order(), func(h string) bool { return h != "box-b" })); n != 3 || s.asked != 3 {
		t.Errorf("took a slot %d times and asked %d times; want 3 and 3: twice given back, then kept", n, s.asked)
	}
}

// While the load isn't watched, nothing is asked and nothing waits.
func TestNoSettleWithoutALoadToWatch(t *testing.T) {
	m := newMachine(0.5)
	s := &settling{machine: m, fresh: 99}
	g := m.gate(nil)
	g.Slots, g.Below = s, 0
	slot, err := g.Admit(t.Context(), entry("box-b"))
	if err != nil {
		t.Fatal(err)
	}
	_ = slot.Release()
	if s.asked != 0 {
		t.Errorf("asked %d times with no load watched", s.asked)
	}
}

// A start that never settles within the load wait defers the build as a
// loaded machine, keeping its place.
func TestAStartThatNeverSettlesDefersAsLoad(t *testing.T) {
	m := newMachine(0.5)
	m.free = 2
	other, _ := m.TryAcquire("kiln watch /boxes/other")
	defer func() { _ = other.Release() }()
	g := m.gate(nil)
	g.Slots, g.LoadWait = &settling{machine: m, fresh: 1 << 30}, 20*time.Millisecond
	_, err := g.Admit(t.Context(), entry("box-b"))
	if !errors.Is(err, ports.ErrMachineLoaded) || !strings.Contains(err.Error(), "moments ago") {
		t.Errorf("err = %v, want the fresh start named", err)
	}
}

// stepClock moves on by whatever is waited for, at once.
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	c.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- now
	return ch
}

// On a machine where another build always seems to have just started, a
// build holds back for StartSettle at most, then starts: never longer,
// however long its load wait.
func TestTheHoldForAFreshStartEndsAfterAMinute(t *testing.T) {
	m := newMachine(0.5)
	m.free = 2
	other, _ := m.TryAcquire("kiln watch /boxes/other")
	defer func() { _ = other.Release() }()
	clock := &stepClock{now: time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)}
	g := m.gate(nil)
	g.Slots, g.Clock, g.Poll, g.LoadWait = &settling{machine: m, fresh: 1 << 30}, clock, 10*time.Second, time.Hour
	start := clock.Now()
	slot, err := g.Admit(t.Context(), entry("box-b"))
	if err != nil {
		t.Fatalf("held past the minute: %v", err)
	}
	_ = slot.Release()
	if held := clock.Now().Sub(start); held < StartSettle || held > StartSettle+g.Poll {
		t.Errorf("held back %v, want %v, at most one poll more", held, StartSettle)
	}
}

// A load wait that has run out by a look within the minute defers the
// build.
func TestAShortLoadWaitDefersAHold(t *testing.T) {
	m := newMachine(0.5)
	m.free = 2
	other, _ := m.TryAcquire("kiln watch /boxes/other")
	defer func() { _ = other.Release() }()
	clock := &stepClock{now: time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)}
	g := m.gate(nil)
	g.Slots, g.Clock, g.Poll, g.LoadWait = &settling{machine: m, fresh: 1 << 30}, clock, 10*time.Second, 45*time.Second
	_, err := g.Admit(t.Context(), entry("box-b"))
	if !errors.Is(err, ports.ErrMachineLoaded) || !strings.Contains(err.Error(), "moments ago") {
		t.Errorf("err = %v, want deferred for the fresh start", err)
	}
}

// The minute that ends first decides: with a load wait just over it, a poll
// past both ends starts the build, the hold having ended first.
func TestTheHoldThatEndsFirstDecides(t *testing.T) {
	m := newMachine(0.5)
	m.free = 2
	other, _ := m.TryAcquire("kiln watch /boxes/other")
	defer func() { _ = other.Release() }()
	clock := &stepClock{now: time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)}
	g := m.gate(nil)
	g.Slots, g.Clock, g.Poll, g.LoadWait = &settling{machine: m, fresh: 1 << 30}, clock, 7*time.Second, 63*time.Second
	slot, err := g.Admit(t.Context(), entry("box-b"))
	if err != nil {
		t.Fatalf("deferred though the hold ended first: %v", err)
	}
	_ = slot.Release()
}
