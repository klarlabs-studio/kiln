package ports

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// BuildSlot is one held claim on the machine's build capacity, released when
// the job is done.
type BuildSlot interface {
	Release() error
}

// PublishLock is held by a publish for its builder's whole life, and by a
// trusted run for its start checks: a trusted run never compares the
// engine's containers beside a publish's live builder, and never removes a
// live one as a leftover.
type PublishLock interface {
	// TryTake takes the lock for holder, or fails with ErrPublishRunning
	// while someone else holds it.
	TryTake(holder string) (BuildSlot, error)
}

// ErrPublishRunning reports a held publish lock. It is a busy slot to
// admission: the build waits in line and keeps its place.
var ErrPublishRunning = fmt.Errorf("%w: a publish or a trusted run's start checks hold the publish lock", ErrNoBuildSlot)

// StartChecks is an admitted slot whose run reports the end of its start
// checks: the slot gives back the publish lock it was admitted with, and
// keeps the build slot.
type StartChecks interface {
	// HoldsPublishLock reports whether the slot still holds the lock.
	HoldsPublishLock() bool
	// EndStartChecks gives the publish lock back. Once is enough; more do
	// nothing.
	EndStartChecks()
}

// ErrNoBuildSlot reports that every build slot on the machine is taken. Like
// ErrRepoBusy it is not a failure of the work that asked: nothing is wrong
// with the commit, the machine is simply full.
var ErrNoBuildSlot = errors.New("no build slot free on this machine")

// ErrUserBusy reports that another run of the same user holds the user's run
// lock, or that another box of the user waited for it longer (ADR 0017
// amendment 1). Like ErrRepoBusy it is not a failure: the box asks again at
// its next tick, keeping its turn.
var ErrUserBusy = errors.New("another run of this user holds its run lock")

// BuildSlots bounds how many kiln builds run on one machine at once, across
// every repository and every process.
//
// The repository lock serialises work on one checkout and says nothing about
// the box as a whole. A Mac running eight box agents on the same half-hour
// schedule started eight `go test -race` runs and docker builds in the same
// minute; the machine went 11.8 GB into swap and builds failed with "no space
// left on device" — failures that were then blamed on the commits.
//
// Waiting for a slot is not the slots' business: the admission gate waits,
// in queue order, and takes a slot only when the build can start at once.
type BuildSlots interface {
	// TryAcquire takes a free slot without waiting, or returns ErrNoBuildSlot.
	TryAcquire(holder string) (BuildSlot, error)
	// Probe reports whether a slot is free without keeping one: nil when one
	// is, ErrNoBuildSlot naming the holders when none is. A build that may
	// not start yet asks this to tell a machine loaded by the build holding
	// the slot from a machine loaded by something else.
	Probe() error
}

// RecentStarts tells whether another build took its slot so recently that
// the machine's load does not show it yet (#414).
type RecentStarts interface {
	// StartedWithin reports whether a slot other than own was taken less
	// than d before now and is still held.
	StartedWithin(own BuildSlot, d time.Duration, now time.Time) bool
}

// BuildQueue orders the builds on one machine that are waiting to start,
// across every repository and every process.
//
// A slot taken by whoever polls first after a release is not a turn: a box
// that joined last could take it from one that had waited an hour, and a box
// waiting for the load to drop had to keep its slot to keep its turn, which
// starved every other box on the machine (#182). The queue holds the turn so
// that the slot does not have to.
//
// A place belongs to a revision of a ref, not to the process waiting in it
// (#180). A build deferred at the end of its wait, or whose process is
// restarted, keeps its place as a reservation: the revision that comes back
// for it takes it up again instead of joining at the back. Nobody waits
// behind a reservation but the box that just built, and that only while the
// reservation is fresh (#217).
//
// A ref's place goes to its newest revision, never to whichever joined last:
// the same revision asking again never displaces itself, and a revision older
// than the one in line yields to it with ErrSuperseded.
type BuildQueue interface {
	// Join takes entry's place in line, to wait in it: the place its ref
	// already holds, or a new one at the back of its priority.
	Join(ctx context.Context, entry QueueEntry) (QueueTicket, error)
	// Reserve keeps entry's place without waiting in it, for a build a
	// tick defers without asking. It returns how many places are ahead.
	// A reservation never takes the place of a build waiting for its ref:
	// that build is the one that starts.
	Reserve(ctx context.Context, entry QueueEntry) (int, error)
}

// QueueLook is a BuildQueue that can say whether builds other than one
// ref's wait for the machine (#412).
type QueueLook interface {
	// Others counts the places in line that are not entry's ref's own:
	// waited in, reserved by a deferred build, or a run by hand.
	Others(ctx context.Context, entry QueueEntry) (int, error)
	// Withdraw removes entry's ref's places nobody waits in.
	Withdraw(ctx context.Context, entry QueueEntry) error
}

// QueuePriority orders the line before arrival does. Lower goes first.
type QueuePriority int

const (
	// The values are explicit because they are on disk: a queue file's name
	// carries its entry's priority, so a value must never be renumbered
	// (#248). A new priority takes a new value.

	// PriorityTrunk is the default branch and release tags: what the
	// project ships and every pull request is measured against.
	PriorityTrunk QueuePriority = 0
	// PriorityChange is a proposed change: a pull request head.
	PriorityChange QueuePriority = 1
	// PriorityRetry is a pull request head that keeps failing for the box's
	// reasons (#203): it waits behind fresh work, and is never dropped.
	PriorityRetry QueuePriority = 2
	// PriorityBackground is work nobody is waiting on: a box's scheduled
	// tasks (#196). It goes after every build, a retried one included.
	PriorityBackground QueuePriority = 3
)

// QueueEntry is a build asking for a place in line.
type QueueEntry struct {
	// Holder names the waiting process, for whoever reads the line.
	Holder string
	// Repo and Ref name what the place belongs to. Either empty means the
	// place is the process's alone: it is given up, not kept, when the
	// wait ends.
	Repo, Ref string
	// SHA is the revision of Ref waiting.
	SHA      string
	Priority QueuePriority
	// Fetched means SHA is the ref's head as the caller just fetched it: a
	// box's tick, which is authoritative about the ref. A fetched revision
	// takes the ref's place from a reservation, which nobody waits in,
	// whatever Supersedes says: the ref may have been rewound.
	Fetched bool
	// Supersedes reports whether SHA takes the place of waiting, another
	// revision of Ref already in line: whether the ref has moved on from
	// waiting to SHA. Nil never does, so the entry yields to any other
	// revision in line. Asked under the queue's lock: it must be quick.
	Supersedes func(waiting string) bool
	// Due is when the entry's box asks again if this wait runs out: its
	// tick's start plus its interval. Zero when the box does not know its
	// interval. The box that just built waits for a deferred box's
	// reservation until then, and not much past it (#217).
	Due time.Time
}

// Keyed reports whether the entry's place outlives its wait.
func (e QueueEntry) Keyed() bool {
	return e.Repo != "" && e.Ref != ""
}

// QueueView is what a ticket sees of the line.
type QueueView struct {
	// Ahead names the builds waiting ahead of this one, first in line
	// first. Empty means this one is next.
	Ahead []string
	// Place counts every place ahead of this one: the waiting builds and
	// the reservations of builds that will come back for theirs.
	Place int
	// Superseded means a newer revision of the same ref joined after
	// this one and holds its place now. The same revision asking again
	// never supersedes it.
	Superseded bool
}

// ErrSuperseded reports a build whose place a newer revision of the same ref
// took while it waited. Not a failure and not a deferral: the revision is
// stale, and the newer one is built in its place.
var ErrSuperseded = errors.New("a newer revision of this ref took its place in line")

// QueueTicket is one place in the BuildQueue.
type QueueTicket interface {
	// Look reports the line as it stands.
	Look(ctx context.Context) (QueueView, error)
	// Start leaves the line because the build took a slot, and makes its
	// repository the box that just built: its next build goes behind the
	// other boxes in line and their fresh reservations (#217), so a box with
	// a backlog takes turns with the others rather than running it all.
	Start(ctx context.Context) error
	// Keep stops waiting but keeps the place, for the next time this ref
	// asks. A place that is not keyed is given up instead.
	Keep() error
	// Leave gives the place up. Safe to call twice, and after Start or
	// Keep.
	Leave() error
}
