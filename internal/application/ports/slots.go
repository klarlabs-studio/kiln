package ports

import (
	"errors"
)

// BuildSlot is one held claim on the machine's build capacity, released when
// the job is done.
type BuildSlot interface {
	Release() error
}

// ErrNoBuildSlot reports that every build slot on the machine is taken. Like
// ErrRepoBusy it is not a failure of the work that asked: nothing is wrong
// with the commit, the machine is simply full.
var ErrNoBuildSlot = errors.New("no build slot free on this machine")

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

// BuildQueue orders the builds on one machine that are waiting to start,
// across every repository and every process, first come first served.
//
// A slot taken by whoever polls first after a release is not a turn: a box
// that joined last could take it from one that had waited an hour, and a box
// waiting for the load to drop had to keep its slot to keep its turn, which
// starved every other box on the machine (#182). The queue holds the turn so
// that the slot does not have to.
type BuildQueue interface {
	// Join puts holder at the back of the queue.
	Join(holder string) (QueueTicket, error)
}

// QueueTicket is one place in the BuildQueue, held until Leave. A ticket
// whose process dies leaves the queue with it.
type QueueTicket interface {
	// Ahead names the live tickets that joined before this one, the first
	// in line first. Empty means this ticket is at the head.
	Ahead() ([]string, error)
	// Leave gives the place up. Safe to call twice.
	Leave() error
}
