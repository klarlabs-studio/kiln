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

// RepublishTimeout bounds one republish's work on the remote and the forge,
// as one deadline shared by every step: the push of the notes ref, the read
// of the remote's that confirms it, and where warden posts its status, the
// post and the reads of it after. It is short and holds no build slot; a
// remote that has not answered by then is retried on the usual backoff.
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
//   - where the commit's warden configuration publishes warden's own
//     status, which a gate run posts only when it pushed the note itself,
//     the box can ask warden to post it for an existing note (`warden
//     status publish`, #200), and the clone's remote is the box's pinned
//     repository by its fetch and every push URL; otherwise the commit goes
//     to the gate.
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
//
// Where warden posts its own status, warden is asked to post it once the
// note is confirmed on the remote; warden verifies the note there again and
// decides the context from the repository's default branch. A status that
// does not land fails the run and sends the commit to the gate, whose run
// posts it: a republish never loops on a status.
func (e *Engine) Republish(ctx context.Context, req Request) (*run.Run, error) {
	if err := forkClaim(req); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotRepublishable, err)
	}
	pipeline, source, err := e.pipelineFor(ctx, req, e.Log)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotRepublishable, err)
	}
	req.Pipeline, req.ownPlan = pipeline, ownPlan(source, req.SHA)
	policy := isolation.For(req.Event, req.Fork)
	failed, err := e.republishCandidate(req, policy)
	if err != nil {
		return nil, err
	}

	r := run.New(req.SHA, req.Ref, req.Event.String(), req.Fork, req.Repo)
	r.Inputs = e.Inputs(req.Pipeline)
	r.Pipeline = source
	r.Skipped, r.Republished, r.Note = true, true, failed.Note
	_, r.Attempt = e.triggerOf(req, r.Inputs)
	r.Trigger = run.TriggerRepublish
	log := e.Log.With("run", r.ID, "sha", run.ShortSHA(req.SHA), "event", req.Event.String())

	// warden verify and git run with the box's credentials from here on, so
	// the guards come first, as in Execute: nothing an untrusted run
	// planted — a binary on PATH, git configuration — runs before them.
	err = e.trustedMayStart(ctx, req.Dir, req.Slot, log)
	endStartChecks(req.Slot)
	if err != nil {
		return e.failed(r, err, log)
	}
	why, postStatus := e.proofRefusal(ctx, req, policy, failed.Note)
	if why != "" {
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
	err = e.publishProof(ctx, req, r, failed.Note, postStatus, RepublishTimeout, log)
	timing(r).Publication = time.Since(started).Round(time.Millisecond).String()

	reason := "the gate passed in an earlier run; its signed note is now on " + remoteOf(req)
	conclusion, title, summary := ports.ProveSummary(true, reason, err)
	e.report(ctx, func() error {
		return e.complete(ctx, ports.NameProve, req.SHA, conclusion, title, summary)
	}, log, ports.NameProve)
	if err != nil {
		log.Error("republish failed", "err", err)
		if errors.Is(err, ports.ErrStatusUnpublished) {
			// The note is out; its status is not. The gate posts both.
			r.RepublishRefused = "warden could not post its status for the republished note"
		}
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
// when it may, and whether warden's own status is to be posted for it.
// These checks run warden and git, so only after the guards.
//
// The note verified is the exact object the failed run's gate wrote and the
// republish pushes, not whatever the box's notes ref holds when warden reads
// it (#213): an untrusted run can write that ref, so verifying the ref and
// then comparing its id would be two reads that need not agree. As in
// publishNote, the box must still hold that object afterwards.
func (e *Engine) proofRefusal(ctx context.Context, req Request, policy isolation.Policy, note string) (string, bool) {
	if e.NoteVerifier == nil {
		return "no verifier for one exact note is configured", false
	}
	if v := e.NoteVerifier.VerifyNote(ctx, req.Dir, req.SHA, note, policy); !v.Skip() {
		return "the note the failed run's gate wrote is not an exact, trusted, full-scope proof: " + v.Reason, false
	}
	posts, err := e.Republisher.WardenPostsStatus(ctx, req.Dir, req.SHA)
	if err == nil && posts && !e.canPublishStatus(ctx) {
		return "warden posts its own status for this commit, and this box cannot ask warden to post it " +
			"for an existing note (warden status publish, warden v0.50.0)", false
	}
	if err != nil {
		return "warden's status configuration for this commit could not be read", false
	}
	// Warden reads the note from the remote it is given and posts the
	// status for it there, so the push and the status go to the box's
	// pinned repository or nowhere: checked before anything is pushed.
	if posts {
		if err := e.StatusPublisher.PinnedRemote(ctx, req.Dir, remoteOf(req)); err != nil {
			return "the clone's remote " + remoteOf(req) + " is not the box's pinned repository, by its fetch or push URL", false
		}
	}
	// The push sends the box's note for the commit, so the box must still
	// hold the very object just verified.
	if local, err := e.Republisher.LocalNote(ctx, req.Dir, req.SHA); err != nil || local != note {
		return "the box's note for this commit is not the one the failed run's gate wrote", false
	}
	return "", posts
}

// canPublishStatus says whether this box can ask warden to post its status
// for an existing note.
func (e *Engine) canPublishStatus(ctx context.Context) bool {
	return e.StatusPublisher != nil && e.StatusPublisher.CanPublishStatus(ctx)
}

// defaultBranchRead is warden's status setting on the default branch's tip,
// as kiln read it once for a republish: the tip it gives warden as
// --trusted-anchor and the context it reads the forge under afterwards.
// err is set when it could not be read; the setting is then empty, and no
// anchor is given.
type defaultBranchRead struct {
	setting ports.DefaultBranchStatus
	err     error
}

// readDefaultBranch reads the default branch's status setting, before
// warden is asked to post, so that warden and kiln read the same commit
// (ADR 0015 §2.6): the remote default branch's tip can move between two
// reads of it.
func (e *Engine) readDefaultBranch(ctx context.Context, req Request) defaultBranchRead {
	if e.DefaultBranchStatus == nil {
		return defaultBranchRead{err: errors.New("no reader for the default branch's status setting")}
	}
	setting, err := e.DefaultBranchStatus.DefaultBranchStatusContext(ctx, req.Dir, remoteOf(req))
	if err != nil {
		return defaultBranchRead{err: err}
	}
	return defaultBranchRead{setting: setting}
}

// publishProof pushes note and confirms the remote holds it, and where
// postStatus asks warden to post its own status for it and records on r
// what the forge shows (#200, #355). A republish and a gate run whose warden
// could not push its note both publish through it, in this order: the push
// confirmed, the default branch's tip read once, `warden status publish`
// anchored to that tip, the forge read under its context. One deadline,
// timeout, covers all of it, or the earlier one ctx already carries. Where
// a status is posted, the caller has checked before calling that the
// clone's remote is the box's pinned one: a gate run under the deadline it
// then passes in, so that the check is covered too; a republish before its
// own remote work, among the checks that may refuse it.
func (e *Engine) publishProof(
	ctx context.Context, req Request, r *run.Run, note string, postStatus bool, timeout time.Duration, log ports.Logger,
) error {
	remoteCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := e.pushNote(remoteCtx, req, note, timeout); err != nil || !postStatus {
		return err
	}
	main := e.readDefaultBranch(remoteCtx, req)
	err := e.StatusPublisher.PublishStatus(remoteCtx, req.Dir, remoteOf(req), req.SHA, main.setting.Tip)
	return e.recordPostedStatus(remoteCtx, req, r, main, err, log)
}

// recordPostedStatus records on r what the forge shows for warden's
// status after `warden status publish`, as a gate run records it (#343),
// under the context warden posted it under: the default branch tip's, read
// once and given to warden as its anchor (ADR 0015 §2.6), never the
// commit's own, which a fork can set to another check's name. It returns published, the publish's own outcome; where that failed
// and the forge shows success nonetheless, it adds ErrStatusUnconfirmed,
// naming the context, so the failed check says the success may be stale.
// Kiln never posts that status itself.
func (e *Engine) recordPostedStatus(
	ctx context.Context, req Request, r *run.Run, main defaultBranchRead, published error, log ports.Logger,
) error {
	statusContext := main.setting.Context
	switch {
	case e.Statuses == nil:
		r.GateStatus = run.GateStatusUnknown
		log.Warn("kiln cannot read warden's status for the published note; recorded as unknown")
		return published
	case main.err != nil:
		r.GateStatus = run.GateStatusUnknown
		log.Warn("could not read warden's status setting on the default branch; recorded as unknown",
			"err", run.WithoutOutput(main.err))
		return published
	case !main.setting.On:
		// Warden posts only where the default branch turns it on; a config
		// kiln cannot settle (one that only extends another) is not read
		// under a guessed name.
		r.GateStatus = run.GateStatusUnknown
		log.Warn("the default branch does not turn warden's status on as kiln reads it; recorded as unknown",
			"context", statusContext)
		return published
	}
	r.GateStatus = e.readGateStatus(ctx, req.SHA, statusContext, log)
	if published != nil && r.GateStatus == run.GateStatusSuccess {
		return fmt.Errorf("%w; %w: %s", published, ports.ErrStatusUnconfirmed, statusContext)
	}
	return published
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
