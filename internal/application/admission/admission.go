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
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// DefaultPoll is how often a waiting build looks at its place, the load and
// the slots. Each look is a directory read, a sysctl and a few flock calls.
const DefaultPoll = 2 * time.Second

// Gate admits builds to the machine.
type Gate struct {
	// Slots bounds concurrent builds across the machine. Nil means no
	// limit.
	Slots ports.BuildSlots
	// User is the run lock of a user other boxes run as too
	// (KILN_SHARED_USER, ADR 0017 amendment 1): one run of the user at a
	// time, so one box's sweep never stops a sibling's build. Nil: no
	// such lock.
	User ports.UserRunLock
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
	// Clock is what the waits are timed and charged by. Nil is the
	// machine's clock; a test sets its own, so it measures the waits and
	// not how fast a loaded machine runs everything around them.
	Clock Clock
}

// Clock tells the time and waits.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// systemClock is the machine's clock.
type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Admit waits for entry's turn and returns a held build slot once the build
// can start.
//
// A keyed entry's place outlives the wait (#180). A wait that runs out, or a
// box stopped while it waits, keeps the place, and the next time the ref asks
// it takes the place up again instead of joining at the back. A deferral is
// a *Deferral saying whether the place was kept and how far back it is. A
// newer revision of the ref joining while this one waits takes the place
// over: this one returns ports.ErrSuperseded and is not built. So does one
// older than the revision already in line, at once.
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
//
// On a user other boxes run as too, the user's run lock comes first: before
// the line and the slot, and given back after the slot (ADR 0017 amendment
// 1). A build waiting for it holds no place in line, so two runs of one user
// never wait on each other crosswise. Its wait is part of SlotWait.
func (g Gate) Admit(ctx context.Context, entry ports.QueueEntry, kv ...any) (ports.BuildSlot, error) {
	log := g.logger().With(kv...)
	user, userWaited, err := g.takeUser(ctx, entry.Holder, log)
	if err != nil {
		return nil, err
	}
	slot, err := g.admit(ctx, entry, userWaited, log)
	if err != nil {
		if user != nil {
			_ = user.Release()
		}
		return nil, err
	}
	slot.user = user
	return slot, nil
}

// admit is Admit once the user's run lock is held: the line, the load and
// the slot. userWaited is already charged to SlotWait.
func (g Gate) admit(ctx context.Context, entry ports.QueueEntry, userWaited time.Duration, log ports.Logger) (admitted, error) {
	ticket, err := g.join(ctx, entry)
	if errors.Is(err, ports.ErrSuperseded) {
		log.Info("superseded: a newer revision of this ref is already in line; not building")
	}
	if err != nil {
		return admitted{}, err
	}

	w := waiter{gate: g, holder: entry.Holder, keyed: entry.Keyed(), log: log, slotWaited: userWaited}
	slot, err := w.wait(ctx, ticket)
	switch {
	case err == nil:
		// The build has its slot: out of the line, and the same
		// repository's reservations to the back. A failure here leaves
		// the line tidy and the build running.
		if serr := ticket.Start(ctx); serr != nil {
			w.log.Warn("could not update the build queue as the build starts", "err", serr)
			_ = ticket.Leave()
		}
		return admitted{BuildSlot: slot, waits: Waits{Load: w.loadWaited, Slot: w.slotWaited}}, nil
	case errors.Is(err, ports.ErrNoBuildSlot), errors.Is(err, ports.ErrMachineLoaded):
		return admitted{}, w.deferral(ticket, err)
	case ctx.Err() != nil:
		// A box stopped while it waited: its revision keeps the place for
		// when the box comes back (#180).
		_ = ticket.Keep()
		return admitted{}, err
	default:
		_ = ticket.Leave()
		return admitted{}, err
	}
}

// takeUser waits for the user's run lock, for at most SlotWait, and returns
// it with the time waited. Nil without a User lock.
//
// A run of the same user can hold the lock on purpose, a run without
// secrets included: it blocks its group's builds that long and gains no
// access by it (ADR 0017 amendment 1). Hence the bound, and a deferral that
// names the holder.
func (g Gate) takeUser(ctx context.Context, holder string, log ports.Logger) (ports.BuildSlot, time.Duration, error) {
	if g.User == nil {
		return nil, 0, nil
	}
	clock := g.clock()
	var waited time.Duration
	said := false
	last := clock.Now()
	for {
		if err := ctx.Err(); err != nil {
			return nil, waited, err
		}
		lock, err := g.User.TryAcquire(holder)
		if !errors.Is(err, ports.ErrUserBusy) {
			if err == nil && waited > 0 {
				log.Info("the user's run lock is free; going on", "waited", waited.Round(time.Second))
			}
			return lock, waited, err
		}
		if !said {
			said = true
			log.Info("waiting for the user's run lock: another box of this user is building", "busy", err)
		}
		if waited >= g.SlotWait {
			return nil, waited, &Deferral{Err: err}
		}
		select {
		case <-ctx.Done():
			return nil, waited, ctx.Err()
		case <-clock.After(g.poll()):
		}
		now := clock.Now()
		waited += now.Sub(last)
		last = now
	}
}

// Waits is how long an admitted build waited, by what for (#192).
type Waits struct {
	// Load is the time charged to the machine's load.
	Load time.Duration
	// Slot is the time charged to a build slot and the builds ahead.
	Slot time.Duration
}

// admitted is a slot Admit handed out, with what its build waited for and
// the user's run lock it holds, if any.
type admitted struct {
	ports.BuildSlot
	waits Waits
	user  ports.BuildSlot
}

// Release gives the slot back, then the user's run lock: the reverse of the
// order they were taken in.
func (a admitted) Release() error {
	err := a.BuildSlot.Release()
	if a.user != nil {
		if uerr := a.user.Release(); err == nil {
			err = uerr
		}
	}
	return err
}

// WaitsOf is what the build holding slot waited for, when Admit handed it
// out.
func WaitsOf(slot ports.BuildSlot) (Waits, bool) {
	a, ok := slot.(admitted)
	return a.waits, ok
}

// Reserve keeps entry's place in line without waiting in it, for a build a
// tick defers without asking: the machine was already found full or loaded.
// It returns how many places are ahead. A revision older than the one in
// line for its ref yields with ports.ErrSuperseded; a build waiting in line
// for the ref keeps the place, whichever revision it is for.
func (g Gate) Reserve(ctx context.Context, entry ports.QueueEntry) (int, error) {
	if g.Queue == nil {
		return 0, nil
	}
	n, err := g.Queue.Reserve(ctx, entry)
	if err != nil && !errors.Is(err, ports.ErrSuperseded) {
		return 0, fmt.Errorf("keep a place in the build queue: %w", err)
	}
	return n, err
}

// Ancestry says whether one commit is an ancestor of another in a checkout,
// as ports.Git does.
type Ancestry interface {
	Contains(ctx context.Context, dir, sha, tip string) (bool, error)
}

// Supersedes is the judgment a build of sha, in the checkout at dir, gives
// the queue for ports.QueueEntry.Supersedes: whether its ref has moved on to
// sha from waiting, the revision in line.
//
//   - A revision this checkout has never fetched was fetched by somebody
//     after it: sha does not take its place.
//   - Otherwise history decides: sha takes the place of its ancestors, never
//     of its descendants.
//   - When history does not order them, as after a force-push, sha takes the
//     place only if fetched: a box's tick just fetched it as the ref's head.
//     A revision asked for by hand yields to the one in line.
//
// Nil when there is no git to ask: then the build yields to any other
// revision of its ref in line.
func Supersedes(ctx context.Context, git Ancestry, dir, sha string, fetched bool) func(waiting string) bool {
	if git == nil {
		return nil
	}
	ancestor := func(older, newer string) bool {
		ok, err := git.Contains(ctx, dir, older, newer)
		return err == nil && ok
	}
	return func(waiting string) bool {
		// Every commit is its own ancestor; one the checkout lacks is not.
		if !ancestor(waiting, waiting) {
			return false
		}
		if ancestor(waiting, sha) {
			return true
		}
		if ancestor(sha, waiting) {
			return false
		}
		return fetched
	}
}

// Deferral is a build Admit did not start within its wait. It wraps
// ports.ErrNoBuildSlot or ports.ErrMachineLoaded.
type Deferral struct {
	Err error
	// Kept means the build's place in line was kept for its next attempt.
	Kept bool
	// Place counts the places ahead of it when it stopped waiting.
	Place int
}

func (d *Deferral) Error() string { return d.Err.Error() }
func (d *Deferral) Unwrap() error { return d.Err }

// deferral ends a wait that ran out: the place is kept when it can be.
func (w *waiter) deferral(ticket ports.QueueTicket, err error) error {
	d := &Deferral{Err: err, Place: w.place}
	if w.keyed {
		if kerr := ticket.Keep(); kerr != nil {
			w.log.Warn("could not keep the place in the build queue", "err", kerr)
			_ = ticket.Leave()
		} else {
			d.Kept = true
		}
	} else {
		_ = ticket.Leave()
	}
	return d
}

// wait looks until the build can start, the wait runs out, or ctx ends.
func (w *waiter) wait(ctx context.Context, ticket ports.QueueTicket) (ports.BuildSlot, error) {
	clock := w.gate.clock()
	last := clock.Now()
	for {
		// Before every look, the first included: a cancelled call never
		// takes a slot it would only have to give back.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		slot, done, err := w.look(ctx, ticket)
		if done {
			return slot, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-clock.After(w.gate.poll()):
		}
		now := clock.Now()
		w.spent(now.Sub(last))
		last = now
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
	keyed  bool
	log    ports.Logger
	// place is how many places were ahead at the last look.
	place int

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
func (w *waiter) look(ctx context.Context, ticket ports.QueueTicket) (ports.BuildSlot, bool, error) {
	g := w.gate
	view, err := ticket.Look(ctx)
	if err != nil {
		return nil, true, err
	}
	if view.Superseded {
		w.log.Info("superseded: a newer revision of this ref took its place in line; not building")
		return nil, true, ports.ErrSuperseded
	}
	ahead := view.Ahead
	w.ahead, w.place = ahead, view.Place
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

func (g Gate) join(ctx context.Context, entry ports.QueueEntry) (ports.QueueTicket, error) {
	if g.Queue == nil {
		return alone{}, nil
	}
	t, err := g.Queue.Join(ctx, entry)
	if err != nil {
		return nil, fmt.Errorf("join the build queue: %w", err)
	}
	return t, nil
}

func (g Gate) clock() Clock {
	if g.Clock == nil {
		return systemClock{}
	}
	return g.Clock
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

func (alone) Look(context.Context) (ports.QueueView, error) { return ports.QueueView{}, nil }
func (alone) Start(context.Context) error                   { return nil }
func (alone) Keep() error                                   { return nil }
func (alone) Leave() error                                  { return nil }

// PriorityFor is the place in line an event's builds take: a pull request
// waits behind the default branch and release tags, which every pull request
// is measured against and which ship.
func PriorityFor(event isolation.Event) ports.QueuePriority {
	if event == isolation.EventPullRequest {
		return ports.PriorityChange
	}
	return ports.PriorityTrunk
}
