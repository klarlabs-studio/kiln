package ports

import (
	"errors"
	"time"
)

// MachineLoad reads how busy the machine is: the one-minute load average
// divided by the number of CPUs. 1.0 is every core busy; 7.0 is seven
// runnable processes for every core.
type MachineLoad interface {
	PerCore() (float64, error)
}

// ErrOversubscribed reports a gate that failed while the machine was
// oversubscribed. It wraps the gate's own failure.
//
// Not a verdict on the commit. A box shares its machine with whatever else
// runs there, and past a few runnable processes per core the gate's
// wall-clock limits — a test worker's start timeout, a deadline in a test —
// fire for reasons that have nothing to do with the change. armada #251
// failed its gate at load 69.8 on 10 cores and passed at load 3. Kiln cannot
// tell such a failure from a real one, so it does not decide: it retries on a
// quieter machine.
var ErrOversubscribed = errors.New("gate result inconclusive: the machine was oversubscribed")

// ErrSelfOversubscribed reports an inconclusive gate whose load was its own:
// the machine was below the threshold when the gate started, and the gate
// took it past, as often as the bound allows for one commit under the same
// inputs (#211). It wraps ErrOversubscribed, so it is still the box's failure
// and still red. What changes is what happens next: a retry would recreate
// the same load, so kiln stops retrying the commit on its own and names the
// fix, which is the gate's parallelism.
var ErrSelfOversubscribed = errors.New("gate result inconclusive: the gate oversubscribes the machine by itself")

// ErrMachineLoaded reports that a build did not start because the machine's
// load stayed at or above the start threshold for the whole admission wait.
// Like ErrNoBuildSlot it is not a failure of the work that asked: nothing ran
// and nothing is recorded, so the next tick builds the commit.
var ErrMachineLoaded = errors.New("machine load at or above the start threshold")

// GateCPU reads the CPU time used by this process's finished children, and
// the machine's CPU count. Read before and after a gate, the difference is
// the CPU the gate's own process tree used once it has exited (#211): what
// separates a gate that loads the machine by itself from one that ran while
// other work did.
//
// A process-wide figure: work this process runs beside the gate is counted
// with it. One build slot per machine (KILN_MAX_PARALLEL=1) keeps that to the
// gate.
type GateCPU interface {
	ChildrenCPU() (time.Duration, error)
	CPUs() int
}
