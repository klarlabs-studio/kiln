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
	"sync"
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
	// Remind is how often a build still waiting for the same reason says so
	// again, with how long it has waited, so a long wait is never silent
	// (#399). Zero says each reason once, when the wait for it begins.
	Remind time.Duration
	// Publish is the publish lock an admitted build takes with its slot,
	// for its start checks (ports.PublishLock). A held lock is a busy slot:
	// the build gives the slot back and waits in line. Nil takes none.
	Publish ports.PublishLock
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
func (g Gate) Admit(ctx context.Context, entry ports.QueueEntry, kv ...any) (ports.BuildSlot, error) {
	ticket, err := g.join(ctx, entry)
	if errors.Is(err, ports.ErrSuperseded) {
		g.logger().With(kv...).Info("superseded: a newer revision of this ref is already in line; not building")
	}
	if err != nil {
		return nil, err
	}

	w := waiter{gate: g, holder: entry.Holder, keyed: entry.Keyed(), log: g.logger().With(kv...)}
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
		return nil, w.deferral(ticket, err)
	case ctx.Err() != nil:
		// A box stopped while it waited: its revision keeps the place for
		// when the box comes back (#180).
		_ = ticket.Keep()
		return nil, err
	default:
		_ = ticket.Leave()
		return nil, err
	}
}

// Waits is how long an admitted build waited, by what for (#192).
type Waits struct {
	// Load is the time charged to the machine's load.
	Load time.Duration
	// Slot is the time charged to a build slot and the builds ahead.
	Slot time.Duration
}

// admitted is a slot Admit handed out, with what its build waited for.
type admitted struct {
	ports.BuildSlot
	waits Waits
}

// HoldsPublishLock reports whether the slot was admitted with the publish
// lock and still holds it.
func (a admitted) HoldsPublishLock() bool {
	sc, ok := a.BuildSlot.(ports.StartChecks)
	return ok && sc.HoldsPublishLock()
}

// EndStartChecks gives back the publish lock the slot was admitted with.
func (a admitted) EndStartChecks() {
	if sc, ok := a.BuildSlot.(ports.StartChecks); ok {
		sc.EndStartChecks()
	}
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
	// begins and not every poll; and how long the build had waited then,
	// for Gate.Remind.
	said   string
	saidAt time.Duration
	// heldBackSince is when the build first gave a slot back for another's
	// fresh start (#414); zero while it never has.
	heldBackSince time.Time
	// What the last look saw, for the error a wait that runs out ends with.
	load  float64
	busy  error
	ahead []string
}

// mayHoldBack reports whether the build may still give a slot back for
// another build's fresh start: for StartSettle in all, from the first time
// it did, so a machine where builds keep starting never holds it longer.
func (w *waiter) mayHoldBack() bool {
	return w.heldBackSince.IsZero() || w.gate.clock().Now().Sub(w.heldBackSince) < StartSettle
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
		slot, err := g.trySlotAndLock(w.holder)
		if err == nil && w.mayHoldBack() && g.justStarted(slot) {
			// Another build took its slot moments ago: the load read above
			// is from before it. This one gives its slot back and looks
			// again once that start shows (#414). Only the minute ends a
			// hold; a load wait that has run out by a look within it
			// defers the build.
			_ = slot.Release()
			if w.heldBackSince.IsZero() {
				w.heldBackSince = g.clock().Now()
			}
			if w.said != saidSettle {
				w.said = saidSettle
				w.log.Info(saidSettle, "settle", StartSettle)
			}
			w.why, w.busy = forLoad, nil
			if w.loadWaited >= g.LoadWait {
				return nil, true, fmt.Errorf("%w: another build took its slot moments ago and the load does not show it yet",
					ports.ErrMachineLoaded)
			}
			return nil, false, nil
		}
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
	saidSettle = "another build started moments ago; waiting until the machine load shows it"
	saidLoad   = "waiting for the machine load to drop"
	saidSlot   = "waiting for a build slot"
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
	// Said before the wait, so a box that sits quiet explains itself; and
	// again every Remind while the reason holds.
	waited := w.loadWaited + w.slotWaited
	switch {
	case msg != w.said:
		w.said, w.saidAt = msg, waited
		w.log.Info(msg, kv...)
	case g.Remind > 0 && waited-w.saidAt >= g.Remind:
		w.saidAt = waited
		w.log.Info(msg, append(kv, "waited", waited.Round(time.Second).String())...)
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

// StartSettle is how long after another build took its slot a build waits
// before it starts too, while the load is watched: the load average shows a
// start only after some seconds, so two builds starting together would both
// pass on the load from before either (#414).
const StartSettle = time.Minute

// justStarted reports whether another build took its slot less than
// StartSettle ago, with slot just taken. Only while the load is watched,
// and only by slots that can tell.
func (g Gate) justStarted(slot ports.BuildSlot) bool {
	if g.Load == nil || g.Below <= 0 {
		return false
	}
	recent, ok := g.Slots.(ports.RecentStarts)
	if !ok {
		return false
	}
	if w, ok := slot.(*withPublishLock); ok {
		slot = w.BuildSlot
	}
	return recent.StartedWithin(slot, StartSettle, g.clock().Now())
}

func (g Gate) probeSlot() error {
	if g.Slots == nil {
		return nil
	}
	return g.Slots.Probe()
}

// trySlotAndLock is a free slot with the publish lock: both or neither.
func (g Gate) trySlotAndLock(holder string) (ports.BuildSlot, error) {
	slot, err := g.trySlot(holder)
	if err != nil || g.Publish == nil {
		return slot, err
	}
	held, err := g.Publish.TryTake(holder)
	if err != nil {
		_ = slot.Release()
		return nil, err
	}
	return &withPublishLock{BuildSlot: slot, lock: held}, nil
}

// withPublishLock is a build slot admitted with the publish lock, which its
// run gives back when its start checks end (ports.StartChecks).
type withPublishLock struct {
	ports.BuildSlot
	mu   sync.Mutex
	lock ports.BuildSlot
}

func (s *withPublishLock) HoldsPublishLock() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lock != nil
}

func (s *withPublishLock) EndStartChecks() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock != nil {
		_ = s.lock.Release()
		s.lock = nil
	}
}

// Release gives back the lock, if the checks never ended, and the slot.
func (s *withPublishLock) Release() error {
	s.EndStartChecks()
	return s.BuildSlot.Release()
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
