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
// It returns ports.ErrNoBuildSlot when SlotWait runs out, ports.ErrMachineLoaded
// when LoadWait runs out, and ctx's error when it is cancelled. Neither of the
// first two judges the commit: nothing ran.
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

// waiter is one build's wait: what it is waiting for and how long it has
// waited for each.
type waiter struct {
	gate   Gate
	holder string
	log    ports.Logger

	// forLoad is true while the build is first in line and held only by
	// the load. The time it spends so counts against LoadWait; any other
	// waiting counts against SlotWait.
	forLoad    bool
	loadWaited time.Duration
	slotWaited time.Duration
	// Each reason is said once when the wait for it begins, not every poll.
	saidQueue, saidLoad, saidSlot bool
	// What the last look saw, for the error a wait that runs out ends with.
	lastBusy  error
	lastAhead []string
}

// spent charges d to whatever the build was waiting for.
func (w *waiter) spent(d time.Duration) {
	if w.forLoad {
		w.loadWaited += d
		return
	}
	w.slotWaited += d
}

// look is one pass: done reports that the wait is over, with a slot or an
// error.
func (w *waiter) look(ticket ports.QueueTicket) (ports.BuildSlot, bool, error) {
	g := w.gate
	ahead, err := ticket.Ahead()
	if err != nil {
		return nil, true, err
	}
	if len(ahead) > 0 {
		w.forLoad = false
		w.lastAhead = ahead
		if !w.saidQueue {
			w.saidQueue = true
			w.log.Info("waiting for a build slot", "queued_ahead", len(ahead), "first", ahead[0])
		}
		return nil, w.slotTimeUp(), w.noSlot()
	}

	if load, held := g.loaded(w.log); held {
		w.forLoad = true
		if !w.saidLoad {
			// Said before the wait, so a box that sits quiet explains
			// itself.
			w.saidLoad = true
			w.log.Info("waiting for the machine load to drop",
				"load_per_core", round(load), "start_below", g.Below, "wait", g.LoadWait)
		}
		if w.loadWaited >= g.LoadWait {
			return nil, true, loadedErr(load, g.Below, w.loadWaited)
		}
		return nil, false, nil
	}
	if w.saidLoad {
		w.log.Info("machine load dropped; starting", "waited", w.loadWaited.Round(time.Second))
		w.saidLoad = false
	}
	w.forLoad = false

	slot, err := g.trySlot(w.holder)
	if !errors.Is(err, ports.ErrNoBuildSlot) {
		return slot, true, err
	}
	w.lastBusy = err
	if !w.saidSlot {
		w.saidSlot = true
		w.log.Info("waiting for a build slot", "busy", err)
	}
	return nil, w.slotTimeUp(), w.noSlot()
}

func (w *waiter) slotTimeUp() bool {
	return w.slotWaited >= w.gate.SlotWait
}

// noSlot is the error a wait that ran out of SlotWait ends with: the slots'
// own answer naming who holds them when the build got as far as asking, the
// queue ahead of it when it did not.
func (w *waiter) noSlot() error {
	if w.lastBusy != nil {
		return w.lastBusy
	}
	if len(w.lastAhead) > 0 {
		return fmt.Errorf("%w: %d build(s) queued ahead, first %s",
			ports.ErrNoBuildSlot, len(w.lastAhead), w.lastAhead[0])
	}
	return ports.ErrNoBuildSlot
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

func loadedErr(load, threshold float64, waited time.Duration) error {
	return fmt.Errorf("%w: %.2f per core, start below %.2f (KILN_ADMIT_LOAD), waited %s (KILN_ADMIT_WAIT)",
		ports.ErrMachineLoaded, load, threshold, waited.Round(time.Millisecond))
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
