package ports

import (
	"context"
	"errors"
)

// ErrToolTampered reports an executable that appeared or changed, where a
// trusted run would execute it, since an untrusted run started (#167).
var ErrToolTampered = errors.New("a binary a trusted run would execute was planted or changed by an untrusted run")

// ToolGuard keeps an untrusted run from leaving a binary behind that a later
// trusted run executes: a `git`, `cosign` or `docker` dropped into a PATH
// directory the box user can write, ahead of the real one (#167). The git
// guard covers configuration; a replaced binary bypasses it.
type ToolGuard interface {
	// Watch records the binaries a trusted run could resolve, before a run
	// without secrets. It refuses, with ErrToolTampered, when an earlier
	// record already shows a change. untrustedHead (a fork's head) keeps
	// the record after the run, as the baseline trusted runs are checked
	// against; any other run's record goes when it finishes clean, since a
	// same-repo author can push to the repository anyway.
	//
	// runID names the run in the record, so a later refusal or report can
	// say which run it was (#179).
	Watch(ctx context.Context, repoDir, runID string, untrustedHead bool) (ToolWatch, error)
	// Verify returns ErrToolTampered when anything recorded at the start of
	// an untrusted run, on this box or another of the same user, has since
	// appeared or changed. A trusted run calls it first and refuses to start
	// on an error.
	Verify(ctx context.Context) error
}

// ToolWatch is one untrusted run's watch.
type ToolWatch interface {
	// Finish returns the paths that appeared or changed during the run. A
	// nil slice means none. Nothing is restored: kiln keeps no copy of a
	// binary, and the record stays, so a trusted run keeps refusing until
	// the operator acknowledges it (kiln box ack-tools).
	// ctx bounds the check; the engine passes one that is not cancelled
	// with the run, so a cancelled run still finishes its watch.
	//
	// outcome is how the run ended, recorded with the observation (#179).
	Finish(ctx context.Context, outcome RunOutcome) ([]string, error)
}

// RunOutcome is how a watched run ended: a fixed label, never the run's
// output (#56).
type RunOutcome string

// The outcomes a tool watch records (#179). An inconclusive gate says why
// it was inconclusive: the machine, not the commit.
const (
	OutcomeSucceeded      RunOutcome = "succeeded"
	OutcomeFailed         RunOutcome = "failed"
	OutcomeOversubscribed RunOutcome = "inconclusive: the machine was oversubscribed"
	OutcomeHostFailed     RunOutcome = "inconclusive: the build host failed"
	OutcomeCancelled      RunOutcome = "cancelled"
)
