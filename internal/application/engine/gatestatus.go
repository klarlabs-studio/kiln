package engine

import (
	"context"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// gateStatusTimeout bounds the forge reads, the wait between them
// included. It only records, so it must never hold a run that already
// passed for long.
const gateStatusTimeout = 30 * time.Second

// gateStatusRecheck is how long kiln waits before it reads the forge a
// second time, when the first read, right after warden posted, showed
// nothing: a status can take a moment to show (#344 review).
const gateStatusRecheck = 5 * time.Second

// recordGateStatus records on r what the forge shows for warden's own
// commit status after this run's gate ran and passed (#343, warden ADR
// 0015 §1).
//
// warden posts that status from inside the gate and exits 0 when the post
// fails, so a missing status shows nowhere but in a pull request that
// waits. kiln looks for itself, as it already does for the note (#79). It
// does not use warden's own report of the post, which an older warden does
// not print: the forge is what branch protection reads.
//
// It never changes the verdict: the run passed, and what is recorded here
// is a count, not a failure. A read that fails is unknown, never missing.
func (e *Engine) recordGateStatus(ctx context.Context, req Request, r *run.Run, log ports.Logger) {
	if e.StatusConfig == nil {
		return
	}
	statusContext, on, err := e.StatusConfig.WardenStatusContext(ctx, req.Dir, req.SHA)
	switch {
	case err != nil:
		r.GateStatus = run.GateStatusUnknown
		log.Warn("could not read whether warden posts its status; recorded as unknown",
			"err", run.WithoutOutput(err))
		return
	case !on:
		return
	case e.Statuses == nil:
		r.GateStatus = run.GateStatusUnknown
		log.Warn("warden posts its status here, but kiln has no forge to read it from; recorded as unknown",
			"context", statusContext)
		return
	}

	r.GateStatus = e.readGateStatus(ctx, req.SHA, statusContext, log)
}

// readGateStatus is what the forge shows for warden's status under
// statusContext for sha, read once more after a pause when it shows
// nothing yet, and logged where it is not success.
func (e *Engine) readGateStatus(ctx context.Context, sha, statusContext string, log ports.Logger) run.GateStatus {
	ctx, cancel := context.WithTimeout(ctx, gateStatusTimeout)
	defer cancel()
	state, found, err := e.Statuses.CommitStatus(ctx, sha, statusContext)
	if err == nil && !found {
		// Nothing yet: read once more before it counts as missing. A wait
		// the limit or a cancellation cuts short is unknown, never missing.
		if err = e.waitForStatus(ctx, gateStatusRecheck); err == nil {
			state, found, err = e.Statuses.CommitStatus(ctx, sha, statusContext)
		}
	}
	status := gateStatusOf(state, found, err)
	switch status {
	case run.GateStatusSuccess:
	case run.GateStatusUnknown:
		reason := "the forge showed an unexpected state: " + state
		if err != nil {
			reason = run.WithoutOutput(err)
		}
		log.Warn("could not read the gate's status from the forge; recorded as unknown, the run's verdict is unchanged",
			"context", statusContext, "why", reason)
	default:
		log.Warn("the gate passed, but its status on the forge is not success; the run's verdict is unchanged",
			"context", statusContext, "status", string(status))
	}
	return status
}

// gateStatusOf is what one forge answer records.
func gateStatusOf(state string, found bool, err error) run.GateStatus {
	switch {
	case err != nil:
		return run.GateStatusUnknown
	case !found:
		return run.GateStatusMissing
	}
	switch s := run.GateStatus(state); s {
	case run.GateStatusSuccess, run.GateStatusPending, run.GateStatusFailure, run.GateStatusError:
		return s
	default:
		return run.GateStatusUnknown
	}
}

// waitForStatus waits d, or less when ctx ends first, which is an error.
func (e *Engine) waitForStatus(ctx context.Context, d time.Duration) error {
	if e.statusWait != nil {
		return e.statusWait(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
