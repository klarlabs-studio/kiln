package admission

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// machine is a fake host with one build slot, a first-come queue and a load
// the test sets. It records what it saw so a test can say how the boxes
// behaved while they waited, not only the order they finished in.
type machine struct {
	mu      sync.Mutex
	free    int
	holders []string
	queue   []*ticket
	load    float64
	// heldAtHighLoad counts slots found held at a load reading that kept a
	// build waiting: a slot nobody can use while its holder waits.
	heldAtHighLoad int
	started        []string
}

// newMachine is a machine with one build slot, the default on a box.
func newMachine(load float64) *machine {
	return &machine{free: 1, load: load}
}

func (m *machine) gate(log ports.Logger) Gate {
	return Gate{
		Slots: m, Queue: m, Load: m,
		Below: 2, LoadWait: time.Minute, SlotWait: time.Minute,
		Poll: time.Millisecond, Log: log,
	}
}

func (m *machine) setLoad(l float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.load = l
}

func (m *machine) PerCore() (float64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.load >= 2 && len(m.holders) > 0 {
		m.heldAtHighLoad++
	}
	return m.load, nil
}

func (m *machine) TryAcquire(holder string) (ports.BuildSlot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.free == 0 {
		return nil, fmt.Errorf("%w: in use by %s", ports.ErrNoBuildSlot, strings.Join(m.holders, "; "))
	}
	m.free--
	m.holders = append(m.holders, holder)
	m.started = append(m.started, holder)
	return &slot{m: m, holder: holder}, nil
}

func (m *machine) Probe() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.free == 0 {
		return fmt.Errorf("%w: in use by %s", ports.ErrNoBuildSlot, strings.Join(m.holders, "; "))
	}
	return nil
}

func (m *machine) Join(_ context.Context, e ports.QueueEntry) (ports.QueueTicket, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := &ticket{m: m, holder: e.Holder}
	m.queue = append(m.queue, t)
	return t, nil
}

// Reserve keeps nothing: the in-memory line has no reservations. It counts
// the builds waiting.
func (m *machine) Reserve(context.Context, ports.QueueEntry) (int, error) {
	return m.queued(), nil
}

// queued is how many builds wait in line.
func (m *machine) queued() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queue)
}

func (m *machine) order() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.started)
}

type slot struct {
	m      *machine
	holder string
}

func (s *slot) Release() error {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	s.m.free++
	s.m.holders = slices.DeleteFunc(s.m.holders, func(h string) bool { return h == s.holder })
	return nil
}

type ticket struct {
	m      *machine
	holder string
}

// Look sees an in-memory line with no reservations: every place ahead is
// somebody waiting.
func (t *ticket) Look(context.Context) (ports.QueueView, error) {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	var ahead []string
	for _, o := range t.m.queue {
		if o == t {
			return ports.QueueView{Ahead: ahead, Place: len(ahead)}, nil
		}
		ahead = append(ahead, o.holder)
	}
	return ports.QueueView{}, errors.New("ticket not in the queue")
}

func (t *ticket) Start(context.Context) error { return t.Leave() }
func (t *ticket) Keep() error                 { return t.Leave() }

func (t *ticket) Leave() error {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	t.m.queue = slices.DeleteFunc(t.m.queue, func(o *ticket) bool { return o == t })
	return nil
}

// eventually polls cond for up to a few seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	// The condition, not a wall-clock limit: on a loaded machine a build
	// can take seconds to take its place, and a limit failed the test for
	// the machine's load, not the code (#347). A build that never does is
	// caught by go test's own -timeout, with every goroutine's stack.
	for !cond() {
		select {
		case <-t.Context().Done():
			t.Fatalf("the test ended waiting for %s", what)
		case <-time.After(time.Millisecond):
		}
	}
}

// build admits holder, keeps the slot until release is closed, and reports
// the error Admit returned.
func build(ctx context.Context, g Gate, holder string, release <-chan struct{}) <-chan error {
	done := make(chan error, 1)
	go func() {
		s, err := g.Admit(ctx, entry(holder))
		if err == nil {
			select {
			case <-release:
			case <-ctx.Done():
			}
			err = s.Release()
		}
		done <- err
	}()
	return done
}

// The acceptance of #182: two boxes, one slot, the load above the threshold.
// Neither holds the slot while it waits, a box that arrives later does not
// jump the line, and once the load drops they run in the order they asked.
func TestBoxesWaitingForTheLoadHoldNoSlotAndRunInRequestOrder(t *testing.T) {
	m := newMachine(6)
	var logs bytes.Buffer
	g := m.gate(obs.NewTo(&logs, "info"))
	release := make(chan struct{})
	close(release)

	a := build(t.Context(), g, "box-a", release)
	eventually(t, "box-a to queue", func() bool { return m.queued() == 1 })
	b := build(t.Context(), g, "box-b", release)
	eventually(t, "box-b to queue", func() bool { return m.queued() == 2 })

	// Both wait a while on a loaded machine.
	time.Sleep(20 * time.Millisecond)
	if got := m.order(); len(got) != 0 {
		t.Fatalf("started %v on a loaded machine", got)
	}

	// A third box arrives during the wait and must not leapfrog.
	c := build(t.Context(), g, "box-c", release)
	eventually(t, "box-c to queue", func() bool { return m.queued() == 3 })

	m.setLoad(0.5)
	for name, done := range map[string]<-chan error{"a": a, "b": b, "c": c} {
		if err := <-done; err != nil {
			t.Fatalf("box-%s: %v", name, err)
		}
	}

	if got, want := m.order(), []string{"box-a", "box-b", "box-c"}; !slices.Equal(got, want) {
		t.Errorf("started in order %v, want the request order %v", got, want)
	}
	if m.heldAtHighLoad != 0 {
		t.Errorf("a slot was held at %d load reading(s) that kept a build waiting", m.heldAtHighLoad)
	}
	if m.queued() != 0 {
		t.Errorf("%d ticket(s) left in the queue", m.queued())
	}
	for _, want := range []string{"waiting for the machine load to drop", "machine load dropped; starting"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log does not name the waiting reason %q:\n%s", want, logs.String())
		}
	}
}

// A box that keeps finding work does not keep the machine: after each build
// it rejoins at the back, behind the box that waited meanwhile.
func TestBoxesWithBacklogsTakeTurns(t *testing.T) {
	m := newMachine(0.5)
	g := m.gate(nil)

	var wg sync.WaitGroup
	box := func(name string) {
		defer wg.Done()
		for i := 1; i <= 3; i++ {
			s, err := g.Admit(t.Context(), entry(fmt.Sprintf("%s#%d", name, i)))
			if err != nil {
				t.Errorf("%s#%d: %v", name, i, err)
				return
			}
			// The build runs until the other box is in line, or has no
			// work left — so the turn at the handoff is decided by the
			// queue and not by who polls first.
			deadline := time.Now().Add(5 * time.Second)
			for m.queued() == 0 && !otherDone(m, name) && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			_ = s.Release()
		}
	}
	wg.Add(1)
	go box("a")
	eventually(t, "box a to start", func() bool { return len(m.order()) == 1 })
	wg.Add(1)
	go box("b")
	wg.Wait()

	want := []string{"a#1", "b#1", "a#2", "b#2", "a#3", "b#3"}
	if got := m.order(); !slices.Equal(got, want) {
		t.Errorf("order %v, want the boxes to alternate %v", got, want)
	}
}

// otherDone reports whether the box other than name has started all three of
// its builds.
func otherDone(m *machine, name string) bool {
	other := "a"
	if name == "a" {
		other = "b"
	}
	n := 0
	for _, s := range m.order() {
		if strings.HasPrefix(s, other+"#") {
			n++
		}
	}
	return n == 3
}

// A build behind a running one waits in line without a slot, and starts when
// the slot frees — not a newcomer that asked at the handoff.
func TestTheHeadOfTheLineTakesTheFreedSlot(t *testing.T) {
	m := newMachine(0.5)
	g := m.gate(nil)
	ctx, cancel := context.WithCancel(t.Context())

	running := make(chan struct{})
	a := build(ctx, g, "box-a", running)
	eventually(t, "box-a to start", func() bool { return len(m.order()) == 1 })

	never := make(chan struct{})
	b := build(ctx, g, "box-b", never)
	eventually(t, "box-b to queue", func() bool { return m.queued() == 1 })

	// The newcomer joins as the slot frees.
	close(running)
	c := build(ctx, g, "box-c", never)
	if err := <-a; err != nil {
		t.Fatal(err)
	}
	eventually(t, "the next build to start", func() bool { return len(m.order()) == 2 })

	if got := m.order()[1]; got != "box-b" {
		t.Errorf("the freed slot went to %s, want box-b, first in line", got)
	}
	cancel()
	if err := <-b; err != nil {
		t.Errorf("box-b: %v", err)
	}
	// c was still in line; the cancel may land before or just after b's
	// release frees the slot for it.
	if err := <-c; err != nil && !errors.Is(err, context.Canceled) {
		t.Errorf("box-c: %v", err)
	}
}

func TestALoadThatOutlastsTheWaitDefersAndGivesUpThePlace(t *testing.T) {
	m := newMachine(6)
	g := m.gate(nil)
	g.LoadWait = 10 * time.Millisecond

	_, err := g.Admit(t.Context(), entry("box-a"))
	if !errors.Is(err, ports.ErrMachineLoaded) {
		t.Fatalf("err = %v, want ErrMachineLoaded", err)
	}
	if m.queued() != 0 {
		t.Errorf("a deferred build left %d ticket(s) in line, blocking the next", m.queued())
	}
	if m.heldAtHighLoad != 0 || m.free != 1 {
		t.Errorf("a deferred build kept a slot")
	}
}

func TestAZeroLoadWaitReadsTheLoadOnce(t *testing.T) {
	reads := 0
	g := Gate{Below: 2, Load: loadFunc(func() (float64, error) { reads++; return 4, nil })}

	if _, err := g.Admit(t.Context(), entry("box-a")); !errors.Is(err, ports.ErrMachineLoaded) {
		t.Fatalf("err = %v, want ErrMachineLoaded", err)
	}
	if reads != 1 {
		t.Errorf("read the load %d times, want 1: a zero wait does not poll", reads)
	}
}

func TestAFullMachineDefersAfterTheSlotWaitAndNamesTheHolder(t *testing.T) {
	m := newMachine(0.5)
	held, _ := m.TryAcquire("kiln watch /boxes/other")
	defer func() { _ = held.Release() }()
	g := m.gate(nil)
	g.SlotWait = 10 * time.Millisecond

	_, err := g.Admit(t.Context(), entry("box-a"))
	if !errors.Is(err, ports.ErrNoBuildSlot) || !strings.Contains(err.Error(), "/boxes/other") {
		t.Fatalf("err = %v, want ErrNoBuildSlot naming the holder", err)
	}
	if m.queued() != 0 {
		t.Errorf("a deferred build left %d ticket(s) in line", m.queued())
	}
}

func TestAWaitBehindTheLineDefersNamingTheFirstInLine(t *testing.T) {
	m := newMachine(0.5)
	g := m.gate(nil)
	first, _ := m.Join(t.Context(), entry("kiln watch /boxes/first"))
	defer func() { _ = first.Leave() }()
	g.SlotWait = 10 * time.Millisecond

	_, err := g.Admit(t.Context(), entry("box-a"))
	if !errors.Is(err, ports.ErrNoBuildSlot) || !strings.Contains(err.Error(), "/boxes/first") {
		t.Fatalf("err = %v, want ErrNoBuildSlot naming the first in line", err)
	}
}

func TestCancellingTheWaitLeavesTheLine(t *testing.T) {
	m := newMachine(6)
	g := m.gate(nil)
	ctx, cancel := context.WithCancel(t.Context())

	done := build(ctx, g, "box-a", nil)
	eventually(t, "box-a to queue", func() bool { return m.queued() == 1 })
	cancel()

	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if m.queued() != 0 {
		t.Errorf("a cancelled build left %d ticket(s) in line", m.queued())
	}
}

func TestAnUnreadableLoadOrNoThresholdAdmits(t *testing.T) {
	cases := map[string]Gate{
		"unreadable":    {Below: 2, Load: loadFunc(func() (float64, error) { return 0, errors.New("no sysctl") })},
		"turned off":    {Below: 0, Load: loadFunc(func() (float64, error) { return 9, nil })},
		"no probe":      {Below: 2},
		"no slot limit": {},
	}
	for name, g := range cases {
		t.Run(name, func(t *testing.T) {
			s, err := g.Admit(t.Context(), entry("box-a"))
			if err != nil {
				t.Fatalf("Admit: %v", err)
			}
			_ = s.Release()
		})
	}
}

func TestASlotThatCannotBeTakenIsAnError(t *testing.T) {
	g := Gate{Slots: brokenSlots{}}
	_, err := g.Admit(t.Context(), entry("box-a"))
	if err == nil || errors.Is(err, ports.ErrNoBuildSlot) {
		t.Fatalf("err = %v, want the slot directory's own error", err)
	}
}

type brokenSlots struct{}

func (brokenSlots) TryAcquire(string) (ports.BuildSlot, error) {
	return nil, errors.New("permission denied")
}

func (brokenSlots) Probe() error { return errors.New("permission denied") }

type loadFunc func() (float64, error)

func (f loadFunc) PerCore() (float64, error) { return f() }

// A running build loads the machine itself. The build next in line waits for
// its slot, charged to the slot wait, and does not give up after the load
// wait for a "machine load" that is the running build's own.
func TestABuildBehindARunningOneWaitsForTheSlotNotTheLoad(t *testing.T) {
	m := newMachine(6)
	running, _ := m.TryAcquire("kiln watch /boxes/running")
	var logs syncBuffer
	g := m.gate(obs.NewTo(&logs, "info"))
	g.LoadWait = 10 * time.Millisecond

	done := build(t.Context(), g, "box-a", closed())
	time.Sleep(100 * time.Millisecond) // ten load waits
	select {
	case err := <-done:
		t.Fatalf("gave up behind a running build: %v", err)
	default:
	}
	if !strings.Contains(logs.String(), "waiting for a build slot") ||
		strings.Contains(logs.String(), "waiting for the machine load") {
		t.Errorf("the log should name the busy slot, not the load:\n%s", logs.String())
	}

	// The build ends and takes its load with it.
	m.setLoad(0.5)
	_ = running.Release()
	if err := <-done; err != nil {
		t.Fatalf("box-a: %v", err)
	}
}

func TestABusySlotOnALoadedMachineDefersAsAFullMachine(t *testing.T) {
	m := newMachine(6)
	running, _ := m.TryAcquire("kiln watch /boxes/running")
	defer func() { _ = running.Release() }()
	g := m.gate(nil)
	g.LoadWait = time.Hour
	g.SlotWait = 10 * time.Millisecond

	_, err := g.Admit(t.Context(), entry("box-a"))
	if !errors.Is(err, ports.ErrNoBuildSlot) || !strings.Contains(err.Error(), "/boxes/running") {
		t.Fatalf("err = %v, want ErrNoBuildSlot naming the running build", err)
	}
}

// Behind the head, a high load with a free slot is what holds the whole
// line, and the waiter says so rather than "no build slot free".
func TestALineHeldByTheLoadSaysTheLoad(t *testing.T) {
	m := newMachine(6)
	first, _ := m.Join(t.Context(), entry("kiln watch /boxes/first"))
	defer func() { _ = first.Leave() }()
	var logs bytes.Buffer
	g := m.gate(obs.NewTo(&logs, "info"))
	g.LoadWait = 10 * time.Millisecond

	_, err := g.Admit(t.Context(), entry("box-a"))
	if !errors.Is(err, ports.ErrMachineLoaded) || !strings.Contains(err.Error(), "queued ahead") {
		t.Fatalf("err = %v, want ErrMachineLoaded naming the line ahead", err)
	}
	if !strings.Contains(logs.String(), "waiting for the machine load to drop") {
		t.Errorf("the log should name the load:\n%s", logs.String())
	}
}

func TestACancelledCallTakesNoSlot(t *testing.T) {
	m := newMachine(0.5)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := m.gate(nil).Admit(ctx, entry("box-a")); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := m.order(); len(got) != 0 {
		t.Errorf("a cancelled call took a slot: %v", got)
	}
}

func closed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// syncBuffer is a log a test can read while a waiting build writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// entry is an unkeyed place for holder: given up when its wait ends.
func entry(holder string) ports.QueueEntry {
	return ports.QueueEntry{Holder: holder}
}

// #192: an admitted build says how long it waited for the load and how long
// for a slot, so a run can record each.
func TestAnAdmittedBuildSaysWhatItWaitedFor(t *testing.T) {
	m := newMachine(6)
	g := m.gate(nil)
	go func() {
		time.Sleep(30 * time.Millisecond)
		m.setLoad(0.5)
	}()
	slot, err := g.Admit(t.Context(), entry("box-a"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slot.Release() }()
	w, ok := WaitsOf(slot)
	if !ok {
		t.Fatal("an admitted slot carries no waits")
	}
	if w.Load < 20*time.Millisecond || w.Slot > w.Load {
		t.Errorf("waits %+v: want the load wait, about 30ms, and little slot wait", w)
	}
	if _, ok := WaitsOf(&slot2{}); ok {
		t.Error("a slot Admit did not hand out has waits")
	}
}

type slot2 struct{}

func (*slot2) Release() error { return nil }
