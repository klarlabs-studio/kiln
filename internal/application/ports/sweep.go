package ports

import (
	"context"
	"errors"
)

// ErrSweepUnavailable says this box cannot tell an untrusted run's processes
// from anyone else's, so none are swept (#237): a macOS box running as the
// operator's own user, where a sweep by uid would kill the operator's
// processes. The run goes ahead and says so; moving the box to its own user
// (ADR 0015) is the fix.
var ErrSweepUnavailable = errors.New("processes an untrusted run leaves behind cannot be swept on this box")

// ErrRunLeftovers reports processes an untrusted run left behind that kiln
// could not prove gone (#237). Trusted runs refuse to start until a sweep
// proves the box clean.
var ErrRunLeftovers = errors.New("an untrusted run left processes behind that kiln could not stop")

// ProcessSweeper stops what a run without secrets leaves running after its
// process group is gone (#237): a process that called setsid() or setpgid()
// is out of reach of the group kill, and could rewrite the clone after the
// guards compared.
type ProcessSweeper interface {
	// Begin marks the start of a run without secrets. ErrSweepUnavailable
	// says this box cannot sweep.
	Begin(ctx context.Context, repoDir string) (RunSweep, error)
	// Clean sweeps what an earlier run of this repository left unproven (a
	// failed sweep, a kiln that died mid-run). A trusted run calls it first
	// and refuses to start on an error.
	Clean(ctx context.Context, repoDir string) error
}

// RunSweep is one run's sweep.
type RunSweep interface {
	// Finish stops every process the run left behind and returns nil only
	// once a fresh listing shows none remain. It is called before the guards
	// compare, so nothing of the run can write after they did.
	Finish(ctx context.Context) error
}
