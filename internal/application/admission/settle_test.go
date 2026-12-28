package admission

import (
	"errors"
	"slices"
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
	if _, err := g.Admit(t.Context(), entry("box-b")); !errors.Is(err, ports.ErrMachineLoaded) {
		t.Errorf("err = %v, want the machine load", err)
	}
}
