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
//     failure under the same inputs (kiln, tools, pipeline), and recorded the
//     object id of the note its gate wrote, which is still the box's note;
//   - the note verifies for this exact commit as signed by a pinned key and
//     covering the full scope (`warden verify --require-signed --key`);
//   - the commit's warden configuration does not publish warden's own
//     status, which only a warden run that pushed the note itself posts.
//
// The ledger checks come first, then the tool and git guards, and only then
// anything that runs warden or git. A refusal found by those is recorded on
// the failed run, so the next attempt is the gate rather than the same
// question.
//
// It then pushes the note, never forced, and confirms the remote holds that
// same note before it posts success. A refused push or an unconfirmed remote
// fails the run as a provenance failure, visibly. A crash after the push is
// recovered by the next attempt: the push is then a no-op.
func (e *Engine) Republish(ctx context.Context, req Request) (*run.Run, error) {
	if err := forkClaim(req); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotRepublishable, err)
	}
	pipeline, err := e.pipelineFor(ctx, req, e.Log)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotRepublishable, err)
	}
	req.Pipeline = pipeline
	policy := isolation.For(req.Event, req.Fork)
	failed, err := e.republishCandidate(req, policy)
	if err != nil {
		return nil, err
	}

	r := run.New(req.SHA, req.Ref, req.Event.String(), req.Fork, req.Repo)
	r.Inputs = e.Inputs(req.Pipeline)
	r.Skipped, r.Republished, r.Note = true, true, failed.Note
	_, r.Attempt = e.triggerOf(req, r.Inputs)
	r.Trigger = run.TriggerRepublish
	log := e.Log.With("run", r.ID, "sha", run.ShortSHA(req.SHA), "event", req.Event.String())

	// warden verify and git run with the box's credentials from here on, so
	// the guards come first, as in Execute: nothing an untrusted run
	// planted — a binary on PATH, git configuration — runs before them.
	if err := e.trustedMayStart(ctx, req.Dir); err != nil {
		return e.failed(r, err, log)
	}
	if why := e.proofRefusal(ctx, req, policy, failed.Note); why != "" {
		// Recorded on the failed run, so the next tick goes to the gate
		// instead of asking warden the same question again.
		failed.RepublishRefused = why
		e.persist(failed, log)
		return nil, fmt.Errorf("%w: %s", ErrNotRepublishable, why)
	}
	log.Info("republishing the proof an earlier run left on the box; the gate does not run again",
		"ref", req.Ref, "note", failed.Note)

	r.Phase = run.PhaseProving
	e.persist(r, log)
	e.report(ctx, func() error { return e.Checks.Start(ctx, ports.NameProve, req.SHA) }, log, ports.NameProve)

	started := time.Now()
	err = e.pushNote(ctx, req, failed.Note, RepublishTimeout)
	timing(r).Publication = time.Since(started).Round(time.Millisecond).String()

	reason := "the gate passed in an earlier run; its signed note is now on " + remoteOf(req)
	conclusion, title, summary := ports.ProveSummary(true, reason, err)
	e.report(ctx, func() error {
		return e.complete(ctx, ports.NameProve, req.SHA, conclusion, title, summary)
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

// republishCandidate is the failed run whose note may be republished, judged
// from the request and the ledger alone: nothing runs. It returns
// ErrNotRepublishable when there is none.
func (e *Engine) republishCandidate(req Request, policy isolation.Policy) (*run.Run, error) {
	refuse := func(why string) (*run.Run, error) { return nil, fmt.Errorf("%w: %s", ErrNotRepublishable, why) }

	if e.Republisher == nil {
		return refuse("republishing is not configured")
	}
	if err := validate(req); err != nil {
		return refuse(err.Error())
	}
	if !e.expectsPublishedNote(policy) {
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
	switch {
	case latest == nil || latest.Cause != run.CauseProvenance:
		return refuse("the last run of this commit was not a provenance failure")
	case latest.Inputs == "" || latest.Inputs != e.Inputs(req.Pipeline):
		return refuse("kiln, its tools or the pipeline changed since the gate ran")
	case latest.Note == "":
		return refuse("the failed run recorded no note")
	case latest.RepublishRefused != "":
		return refuse(latest.RepublishRefused)
	}
	return latest, nil
}

// proofRefusal says why the box's note may not stand in for the gate, or ""
// when it may. These checks run warden and git, so only after the guards.
//
// The note verified is the exact object the failed run's gate wrote and the
// republish pushes, not whatever the box's notes ref holds when warden reads
// it (#213): an untrusted run can write that ref, so verifying the ref and
// then comparing its id would be two reads that need not agree. As in
// publishNote, the box must still hold that object afterwards.
func (e *Engine) proofRefusal(ctx context.Context, req Request, policy isolation.Policy, note string) string {
	if e.NoteVerifier == nil {
		return "no verifier for one exact note is configured"
	}
	if v := e.NoteVerifier.VerifyNote(ctx, req.Dir, req.SHA, note, policy); !v.Skip() {
		return "the note the failed run's gate wrote is not an exact, trusted, full-scope proof: " + v.Reason
	}
	if posts, err := e.Republisher.WardenPostsStatus(ctx, req.Dir, req.SHA); err != nil || posts {
		return "warden posts its own status for this commit, and only a gate run posts it"
	}
	// The push sends the box's note for the commit, so the box must still
	// hold the very object just verified.
	if local, err := e.Republisher.LocalNote(ctx, req.Dir, req.SHA); err != nil || local != note {
		return "the box's note for this commit is not the one the failed run's gate wrote"
	}
	return ""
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

// pushNote pushes note and confirms the remote holds that same note.
func (e *Engine) pushNote(ctx context.Context, req Request, note string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	remote := remoteOf(req)
	if err := e.Republisher.PushNote(ctx, req.Dir, remote, req.SHA, note); err != nil {
		return fmt.Errorf("%w: could not push the note for %s to %s: %w",
			ports.ErrProvenanceUnpublished, run.ShortSHA(req.SHA), remote, err)
	}
	same, err := e.Republisher.RemoteNoteMatches(ctx, req.Dir, remote, req.SHA, note)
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
