package admission

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// events records, in order, what the gate took, joined and released.
type events struct {
	mu sync.Mutex
	ev []string
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ev = append(e.ev, s)
}

func (e *events) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.ev)
}

// recLock is a one-holder lock that records being taken and released. busy
// says whether another process holds it at a look.
type recLock struct {
	name string
	log  *events
	busy func() bool
	// err is what a busy look answers.
	err error
}

func (l *recLock) TryAcquire(string) (ports.BuildSlot, error) {
	if l.busy != nil && l.busy() {
		return nil, l.err
	}
	l.log.add(l.name + " take")
	return releaseFunc(func() error { l.log.add(l.name + " release"); return nil }), nil
}

func (l *recLock) Probe() error {
	if l.busy != nil && l.busy() {
		return l.err
	}
	return nil
}

type releaseFunc func() error

func (f releaseFunc) Release() error { return f() }

// recQueue is the in-memory line, recording each join.
type recQueue struct {
	*machine
	log *events
	err error
}

func (q recQueue) Join(ctx context.Context, e ports.QueueEntry) (ports.QueueTicket, error) {
	if q.err != nil {
		return nil, q.err
	}
	q.log.add("join")
	return q.machine.Join(ctx, e)
}

// stepClock is a clock each wait moves on by exactly the wait, at once: a
// test of the time limits measures them, not the machine's load.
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

// errUserBusy is the answer of a user run lock another run holds.
var errUserBusy = fmt.Errorf("%w: %w: pid 7 (kiln watch /boxes/vorhut vorhut)", ports.ErrNoBuildSlot, ports.ErrUserBusy)

func userGate(log *events, user, slots *recLock) Gate {
	return Gate{
		Slots: slots, Queue: recQueue{machine: newMachine(0), log: log}, User: user,
		SlotWait: 10 * time.Second, Poll: time.Second, Clock: &stepClock{now: time.Unix(0, 0)},
	}
}

// ADR 0017 amendment 1: the user lock is taken before the queue and the
// slot, and given back after the slot. In that order only: a run that
// waited in line, or held the slot, while it waited for its user's lock
// could wait on a sibling that waits on it.
func TestTheUserLockIsTakenBeforeTheLineAndTheSlotAndReleasedAfter(t *testing.T) {
	log := &events{}
	g := userGate(log, &recLock{name: "user", log: log}, &recLock{name: "slot", log: log})

	slot, err := g.Admit(t.Context(), entry("box-a"))
	if err != nil {
		t.Fatal(err)
	}
	if err := slot.Release(); err != nil {
		t.Fatal(err)
	}
	want := []string{"user take", "join", "slot take", "slot release", "user release"}
	if got := log.list(); !slices.Equal(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
}

// A run of the same user holding the lock: the build waits without a place
// in line and without touching the slots, and when the time limit runs out
// it is deferred, as a full machine is, naming the holder.
func TestAHeldUserLockDefersNamingTheHolderWithoutQueueingOrASlot(t *testing.T) {
	log := &events{}
	user := &recLock{name: "user", log: log, busy: func() bool { return true }, err: errUserBusy}
	g := userGate(log, user, &recLock{name: "slot", log: log})

	_, err := g.Admit(t.Context(), entry("box-a"))
	if !errors.Is(err, ports.ErrNoBuildSlot) || !errors.Is(err, ports.ErrUserBusy) {
		t.Fatalf("err = %v, want a deferral (ErrNoBuildSlot) for the user lock (ErrUserBusy)", err)
	}
	if !strings.Contains(err.Error(), "pid 7 (kiln watch /boxes/vorhut vorhut)") {
		t.Errorf("err = %v, want it to name the holder", err)
	}
	var d *Deferral
	if !errors.As(err, &d) || d.Kept {
		t.Errorf("err = %#v, want a Deferral that kept no place", err)
	}
	if got := log.list(); len(got) != 0 {
		t.Errorf("while the user lock was held the gate did %v, want nothing", got)
	}
	if clk := g.Clock.Now(); clk.Sub(time.Unix(0, 0)) > g.SlotWait {
		t.Errorf("waited %s, want the slot wait %s", clk.Sub(time.Unix(0, 0)), g.SlotWait)
	}
}

// The wait for the user lock is part of the slot wait, not added to it: a
// run never waits longer in all than a full machine makes it wait, so a box
// does not stack a tick behind it.
func TestTheUserLockWaitCountsAgainstTheSlotWait(t *testing.T) {
	log := &events{}
	clk := &stepClock{now: time.Unix(0, 0)}
	freeAt := time.Unix(6, 0)
	user := &recLock{name: "user", log: log, err: errUserBusy,
		busy: func() bool { return clk.Now().Before(freeAt) }}
	slotHeld := fmt.Errorf("%w: in use by box-z", ports.ErrNoBuildSlot)
	slots := &recLock{name: "slot", log: log, busy: func() bool { return true }, err: slotHeld}
	g := userGate(log, user, slots)
	g.Clock = clk

	_, err := g.Admit(t.Context(), entry("box-a"))
	if !errors.Is(err, ports.ErrNoBuildSlot) || errors.Is(err, ports.ErrUserBusy) {
		t.Fatalf("err = %v, want the busy slot's deferral", err)
	}
	if waited := clk.Now().Sub(time.Unix(0, 0)); waited > g.SlotWait+g.Poll {
		t.Errorf("waited %s in all, want at most the slot wait %s", waited, g.SlotWait)
	}
	if got := log.list(); !slices.Contains(got, "user release") {
		t.Errorf("a deferred build kept its user lock: %v", got)
	}
}

// An admitted build's slot wait includes the wait for its user's lock, so
// the run records it as queue time (#192).
func TestAnAdmittedBuildCountsTheUserLockWaitAsSlotWait(t *testing.T) {
	log := &events{}
	clk := &stepClock{now: time.Unix(0, 0)}
	user := &recLock{name: "user", log: log, err: errUserBusy,
		busy: func() bool { return clk.Now().Before(time.Unix(3, 0)) }}
	g := userGate(log, user, &recLock{name: "slot", log: log})
	g.Clock = clk

	slot, err := g.Admit(t.Context(), entry("box-a"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slot.Release() }()
	if w, _ := WaitsOf(slot); w.Slot != 3*time.Second {
		t.Errorf("slot wait %s, want the 3s the user lock was held", w.Slot)
	}
}

// Whatever ends the admission after the user lock is taken gives it back.
func TestAFailedAdmissionGivesTheUserLockBack(t *testing.T) {
	log := &events{}
	g := userGate(log, &recLock{name: "user", log: log}, &recLock{name: "slot", log: log})
	g.Queue = recQueue{machine: newMachine(0), log: log, err: errors.New("queue unreadable")}

	if _, err := g.Admit(t.Context(), entry("box-a")); err == nil {
		t.Fatal("admitted with an unreadable queue")
	}
	want := []string{"user take", "user release"}
	if got := log.list(); !slices.Equal(got, want) {
		t.Errorf("events %v, want %v", got, want)
	}
}

// A cancelled wait for the user lock ends with the context's error.
func TestCancellingTheUserLockWaitEndsIt(t *testing.T) {
	log := &events{}
	user := &recLock{name: "user", log: log, busy: func() bool { return true }, err: errUserBusy}
	g := userGate(log, user, &recLock{name: "slot", log: log})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := g.Admit(ctx, entry("box-a")); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
