// Package admission decides when a build may start on a shared machine.
//
// Every surface that builds — a box's watch tick, `kiln run`, an agent's run
// over MCP — asks the one Gate, so a build started by hand waits its turn and
// the machine's load exactly as a box's does.
//
// The order of the questions is the point (#182). A build first takes its
// place in the machine's queue, then waits there for its turn and for the
// load to drop, and takes a build slot only when it can start at once. A box
// that took the slot first and then waited for the load held the only slot
// for 2h29m while fourteen other boxes waited behind it for nothing: the slot
// was idle, the load came from work that was not kiln's, and the waiting box
// never let go.
package admission

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// DefaultPoll is how often a waiting build looks at its place, the load and
// the slots. Each look is a directory read, a sysctl and a few flock calls.
const DefaultPoll = 2 * time.Second

// Gate admits builds to the machine.
type Gate struct {
	// Slots bounds concurrent builds across the machine. Nil means no
	// limit.
	Slots ports.BuildSlots
	// Queue orders the builds waiting to start. Nil means no order: each
	// build behaves as if it were first in line, which is what a test that
	// is not about order should get.
	Queue ports.BuildQueue
	// Load reads the machine's load per core. Nil admits on any load.
	Load ports.MachineLoad
	// Below is the load per core a build waits to fall below before it
	// starts (KILN_ADMIT_LOAD). Zero turns load admission off.
	Below float64
	// LoadWait bounds the time a build at the head of the queue waits for
	// the load to drop (KILN_ADMIT_WAIT). Zero gives up at the first high
	// reading.
	LoadWait time.Duration
	// SlotWait bounds the rest of the wait: for the builds ahead to start and
	// for a slot to free. Zero gives up at the first busy look.
	SlotWait time.Duration
	// Poll is how often a waiting build looks again. Zero uses DefaultPoll.
	Poll time.Duration
	// Log says why a build is waiting. Nil discards.
	Log ports.Logger
}

// Admit waits for holder's turn and returns a held build slot once the build
// can start.
//
// While it waits it holds a place in the queue and no slot: an ineligible
// build never sits on capacity another could use, and it keeps its place,
// so neither a build that joined later nor one that polled at the right
// moment starts ahead of it.
//
// Each look names what the build is waiting for, and the time until the next
// look is charged to that reason's bound. A busy slot is the reason whenever
// one is held — including when the load is high, because a running build
// loads the machine itself, and a wait behind it is a wait for its slot, not
// for somebody else's work to stop. The load is the reason when it is high
// and a slot is free. So a build is deferred with ports.ErrNoBuildSlot when
// SlotWait runs out, with ports.ErrMachineLoaded when LoadWait runs out, and
// ends with ctx's error when it is cancelled. Neither deferral judges the
// commit: nothing ran.
//
// kv is logged with every line, to say which build is waiting.
func (g Gate) Admit(ctx context.Context, holder string, kv ...any) (ports.BuildSlot, error) {
	ticket, err := g.join(holder)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ticket.Leave() }()

	w := waiter{gate: g, holder: holder, log: g.logger().With(kv...)}
	last := time.Now()
	for {
		// Before every look, the first included: a cancelled call never
		// takes a slot it would only have to give back.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		slot, done, err := w.look(ticket)
		if done {
			return slot, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(g.poll()):
		}
		w.spent(time.Since(last))
		last = time.Now()
	}
}

// reason is what a waiting build is waiting for.
type reason int

const (
	// forSlot: a slot is held, or builds ahead in line are about to take
	// the free one. Charged to SlotWait.
	forSlot reason = iota + 1
	// forLoad: the load is high and a slot is free, so only something
	// besides kiln's own builds holds the line. Charged to LoadWait.
	forLoad
)

// waiter is one build's wait: what it is waiting for and how long it has
// waited for each.
type waiter struct {
	gate   Gate
	holder string
	log    ports.Logger

	why        reason
	loadWaited time.Duration
	slotWaited time.Duration
	// The last line logged, so each reason is said when the wait for it
	// begins and not every poll.
	said string
	// What the last look saw, for the error a wait that runs out ends with.
	load  float64
	busy  error
	ahead []string
}

// spent charges d to whatever the build was waiting for.
func (w *waiter) spent(d time.Duration) {
	switch w.why {
	case forLoad:
		w.loadWaited += d
	case forSlot:
		w.slotWaited += d
	}
}

// look is one pass: done reports that the wait is over, with a slot or an
// error.
func (w *waiter) look(ticket ports.QueueTicket) (ports.BuildSlot, bool, error) {
	g := w.gate
	ahead, err := ticket.Ahead()
	if err != nil {
		return nil, true, err
	}
	w.ahead = ahead
	load, high := g.loaded(w.log)
	w.load = load

	if len(ahead) == 0 && !high {
		slot, err := g.trySlot(w.holder)
		if err == nil && w.loadWaited > 0 {
			w.log.Info("machine load dropped; starting", "waited", w.loadWaited.Round(time.Second))
		}
		if !errors.Is(err, ports.ErrNoBuildSlot) {
			return slot, true, err
		}
		w.busy = err
		return w.waitFor(forSlot)
	}

	if !high {
		// Load is fine; the builds ahead go first.
		w.busy = nil
		return w.waitFor(forSlot)
	}

	// The load is high. If a slot is held, the build holding it is most
	// likely what loads the machine: wait for the slot.
	switch err := g.probeSlot(); {
	case errors.Is(err, ports.ErrNoBuildSlot):
		w.busy = err
		return w.waitFor(forSlot)
	case err != nil:
		return nil, true, err
	}
	w.busy = nil
	return w.waitFor(forLoad)
}

const (
	saidLoad = "waiting for the machine load to drop"
	saidSlot = "waiting for a build slot"
)

// waitFor records why the build waits, says so when the reason changes, and
// ends the wait when that reason's bound has run out.
func (w *waiter) waitFor(why reason) (ports.BuildSlot, bool, error) {
	g := w.gate
	w.why = why
	msg, kv := saidSlot, w.slotDetail()
	if why == forLoad {
		msg = saidLoad
		kv = []any{"load_per_core", round(w.load), "start_below", g.Below, "wait", g.LoadWait,
			"queued_ahead", len(w.ahead)}
	}
	// Said before the wait, so a box that sits quiet explains itself.
	if msg != w.said {
		w.said = msg
		w.log.Info(msg, kv...)
	}

	if why == forLoad {
		if w.loadWaited >= g.LoadWait {
			return nil, true, w.loadedErr()
		}
		return nil, false, nil
	}
	if w.slotWaited >= g.SlotWait {
		return nil, true, w.noSlot()
	}
	return nil, false, nil
}

// slotDetail says what holds the slot: its holders when they are known, the
// line ahead otherwise.
func (w *waiter) slotDetail() []any {
	kv := []any{"queued_ahead", len(w.ahead)}
	if len(w.ahead) > 0 {
		kv = append(kv, "first", w.ahead[0])
	}
	if w.busy != nil {
		kv = append(kv, "busy", w.busy)
	}
	return kv
}

// noSlot is the error a wait that ran out of SlotWait ends with: the slots'
// own answer naming who holds them when that is what held the build, the
// line ahead of it when it was not.
func (w *waiter) noSlot() error {
	if w.busy != nil {
		return w.busy
	}
	if len(w.ahead) > 0 {
		return fmt.Errorf("%w: %d build(s) queued ahead, first %s",
			ports.ErrNoBuildSlot, len(w.ahead), w.ahead[0])
	}
	return ports.ErrNoBuildSlot
}

// loadedErr is the error a wait that ran out of LoadWait ends with, naming
// the line ahead when the build was not yet first in it.
func (w *waiter) loadedErr() error {
	g := w.gate
	err := fmt.Errorf("%w: %.2f per core, start below %.2f (KILN_ADMIT_LOAD), waited %s (KILN_ADMIT_WAIT)",
		ports.ErrMachineLoaded, w.load, g.Below, w.loadWaited.Round(time.Millisecond))
	if len(w.ahead) > 0 {
		err = fmt.Errorf("%w, %d build(s) queued ahead", err, len(w.ahead))
	}
	return err
}

// loaded reads the load and reports whether it holds the build back. A load
// that cannot be read admits the build: no reading claims nothing, and a box
// on a platform kiln cannot read must not stop building.
func (g Gate) loaded(log ports.Logger) (float64, bool) {
	if g.Load == nil || g.Below <= 0 {
		return 0, false
	}
	load, err := g.Load.PerCore()
	if err != nil {
		log.Debug("could not read the machine load; starting", "err", err)
		return 0, false
	}
	return load, load >= g.Below
}

func (g Gate) probeSlot() error {
	if g.Slots == nil {
		return nil
	}
	return g.Slots.Probe()
}

func (g Gate) trySlot(holder string) (ports.BuildSlot, error) {
	if g.Slots == nil {
		return noSlot{}, nil
	}
	return g.Slots.TryAcquire(holder)
}

func (g Gate) join(holder string) (ports.QueueTicket, error) {
	if g.Queue == nil {
		return alone{}, nil
	}
	t, err := g.Queue.Join(holder)
	if err != nil {
		return nil, fmt.Errorf("join the build queue: %w", err)
	}
	return t, nil
}

func (g Gate) poll() time.Duration {
	if g.Poll > 0 {
		return g.Poll
	}
	return DefaultPoll
}

func (g Gate) logger() ports.Logger {
	if g.Log == nil {
		return ports.DiscardLogger()
	}
	return g.Log
}

// round keeps a load readable in the log: two decimals say all there is.
func round(f float64) float64 {
	return math.Round(f*100) / 100
}

// noSlot stands in when no limit is configured.
type noSlot struct{}

func (noSlot) Release() error { return nil }

// alone is the ticket of a build with no queue: always first in line.
type alone struct{}

func (alone) Ahead() ([]string, error) { return nil, nil }
func (alone) Leave() error             { return nil }
