package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// ErrNotRepublishable reports that Republish refused before doing anything:
// no proof on the box may stand in for the gate this time. The caller runs
// the gate instead. Nothing was written to the remote, the ledger or a check.
var ErrNotRepublishable = errors.New("no proof on this box may be republished")

// RepublishTimeout bounds one republish: a push of the notes ref and a read
// of the remote's. It is short and holds no build slot; a remote that has not
// answered by then is retried on the usual backoff.
const RepublishTimeout = 2 * time.Minute

// Republish publishes the proof an earlier run of this commit left on the
// box, instead of running the gate again (#188).
//
// That run's gate passed and warden signed its note; only the push of
// refs/notes/warden failed, and the run was recorded as a provenance failure.
// Rerunning the gate to publish a note that already exists cost a full build
// per attempt. Republish reuses the note when, and only when, all of these
// hold, and otherwise returns ErrNotRepublishable having changed nothing:
//
//   - the run is trusted (its note is expected on the remote) and proves
//     only: an event that also publishes artifacts or runs tasks needs the
//     slot anyway, and goes through Execute;
//   - the latest failed run of this commit on this ref was a provenance
//     failure under the same inputs (kiln, tools, pipeline);
//   - the note verifies for this exact commit as signed by a pinned key and
//     covering the full scope (`warden verify --require-signed --key`);
//   - the commit's warden configuration does not publish warden's own
//     status, which only a warden run that pushed the note itself posts.
//
// It then pushes the note, never forced, and confirms the remote holds that
// same note before it posts success. A refused push or an unconfirmed remote
// fails the run as a provenance failure, visibly. A crash after the push is
// recovered by the next attempt: the push is then a no-op.
func (e *Engine) Republish(ctx context.Context, req Request) (*run.Run, error) {
	pipeline, err := e.pipelineFor(ctx, req, e.Log)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotRepublishable, err)
	}
	req.Pipeline = pipeline
	policy := isolation.For(req.Event, req.Fork)
	if err := e.mayRepublish(ctx, req, policy); err != nil {
		return nil, err
	}

	r := run.New(req.SHA, req.Ref, req.Event.String(), req.Fork, req.Repo)
	r.Inputs = e.Inputs(req.Pipeline)
	r.Skipped, r.Republished = true, true
	log := e.Log.With("run", r.ID, "sha", run.ShortSHA(req.SHA), "event", req.Event.String())
	log.Info("republishing the proof an earlier run left on the box; the gate does not run again", "ref", req.Ref)

	// Pushing runs git with the box's credentials, so the same guard as any
	// trusted run: nothing an untrusted run planted may be executed by it.
	if err := e.trustedMayStart(ctx, req.Dir); err != nil {
		return e.failed(r, err, log)
	}

	r.Phase = run.PhaseProving
	e.persist(r, log)
	e.report(ctx, func() error { return e.Checks.Start(ctx, ports.NameProve, req.SHA) }, log, ports.NameProve)

	started := time.Now()
	err = e.republishNote(ctx, req)
	timing(r).Publication = time.Since(started).Round(time.Millisecond).String()

	reason := "the gate passed in an earlier run; its signed note is now on " + remoteOf(req)
	conclusion, title, summary := ports.ProveSummary(true, reason, err)
	e.report(ctx, func() error {
		return e.Checks.Complete(ctx, ports.NameProve, req.SHA, conclusion, title, summary)
	}, log, ports.NameProve)
	if err != nil {
		log.Error("republish failed", "err", err)
		return e.failed(r, err, log)
	}

	r.Succeed()
	e.persist(r, log)
	log.Info("run succeeded", "republished", true, "publication", r.Timing.Publication)
	return r, nil
}

// mayRepublish checks every precondition, in order of cost, before anything
// is written anywhere.
func (e *Engine) mayRepublish(ctx context.Context, req Request, policy isolation.Policy) error {
	refuse := func(why string) error { return fmt.Errorf("%w: %s", ErrNotRepublishable, why) }

	if e.Republisher == nil {
		return refuse("republishing is not configured")
	}
	if err := validate(req); err != nil {
		return refuse(err.Error())
	}
	if !e.expectsPublishedNote(req, policy) {
		return refuse("this run's note is not expected on a remote")
	}
	if !provesOnly(req.Pipeline, req.Event.String(), policy) {
		return refuse("this event also publishes artifacts or runs tasks")
	}
	if e.Store == nil {
		return refuse("no ledger")
	}
	if AlreadyBuilt(e.Store, req.SHA, req.Ref) {
		return refuse("the commit is already built")
	}
	_, _, latest := failureHistory(e.Store, req.SHA, req.Ref)
	if latest == nil || latest.Cause != run.CauseProvenance {
		return refuse("the last run of this commit was not a provenance failure")
	}
	if latest.Inputs == "" || latest.Inputs != e.Inputs(req.Pipeline) {
		return refuse("kiln, its tools or the pipeline changed since the gate ran")
	}

	verdict := e.Provenance.Verify(ctx, req.Dir, req.SHA, policy)
	if !verdict.Skip() {
		return refuse("the note on this box is not an exact, trusted, full-scope proof: " + verdict.Reason)
	}

	posts, err := e.Republisher.WardenPostsStatus(ctx, req.Dir, req.SHA)
	if err != nil || posts {
		return refuse("warden posts its own status for this commit, and only a gate run posts it")
	}
	return nil
}

// provesOnly reports whether the event routes to prove and nothing else that
// would run under this policy.
func provesOnly(p config.Pipeline, event string, policy isolation.Policy) bool {
	if !p.Wants(event, config.StepProve) {
		return false
	}
	if policy.Publish && len(p.ArtifactsFor(event)) > 0 {
		return false
	}
	return len(p.TasksFor(event)) == 0
}

// republishNote pushes the note and confirms the remote holds the same one.
func (e *Engine) republishNote(ctx context.Context, req Request) error {
	ctx, cancel := context.WithTimeout(ctx, RepublishTimeout)
	defer cancel()
	remote := remoteOf(req)
	if err := e.Republisher.PushNote(ctx, req.Dir, remote, req.SHA); err != nil {
		return fmt.Errorf("%w: could not push the note for %s to %s: %w",
			ports.ErrProvenanceUnpublished, run.ShortSHA(req.SHA), remote, err)
	}
	same, err := e.Republisher.RemoteNoteMatches(ctx, req.Dir, remote, req.SHA)
	switch {
	case err != nil:
		return fmt.Errorf("%w: could not confirm the note for %s is on %s: %w",
			ports.ErrProvenanceUnpublished, run.ShortSHA(req.SHA), remote, err)
	case !same:
		return fmt.Errorf("%w: %s does not hold this box's note for %s after the push",
			ports.ErrProvenanceUnpublished, remote, run.ShortSHA(req.SHA))
	}
	return nil
}

// timing is the run's Timing, created on first use.
func timing(r *run.Run) *run.Timing {
	if r.Timing == nil {
		r.Timing = &run.Timing{}
	}
	return r.Timing
}
