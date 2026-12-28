package engine

import (
	"context"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// comparesReattested says the run compares a re-attested note: compare is
// set, and the run is a trusted push to the watched branch.
func (e *Engine) comparesReattested(req Request, policy isolation.Policy) bool {
	_, ok := e.NoteVerifier.(ports.BasedNoteVerifier)
	return (e.ReattestedCompare || e.ReattestedAccept) && ok && e.Republisher != nil && reattestEvent(req, policy)
}

// reattestEvent is a trusted push to the watched branch, a retry included:
// a retry is compared after its gate, and accept refuses to let a note
// stand in for one.
func reattestEvent(req Request, policy isolation.Policy) bool {
	_, branch := watched(req.Pipeline)
	if !strings.HasPrefix(branch, "refs/") {
		branch = "refs/heads/" + branch
	}
	return req.Event == isolation.EventPush && !req.Fork && policy.Skip && req.Ref == branch
}

// reattestedRule says why a re-attested note does not stand in on this box.
func (e *Engine) reattestedRule() string {
	if e.ReattestedAccept {
		return "a re-attested note stands in only by kiln's own check of the remote's note"
	}
	if e.ReattestedCompare {
		return "re-attested notes are compared on this box, never stood in"
	}
	return "re-attested notes are off on this box"
}

// compareReattested judges the remote's re-attested note for a trusted push
// to the watched branch, under compare: only the note as it stood before
// this gate, judged as accept judges it. A note that arrived or changed
// during the gate, or one the remote could not be asked for before it, is
// recorded as such and never judged or counted as verified. Nil when compare
// does not apply, or the remote's note is no re-attestation.
func (e *Engine) compareReattested(ctx context.Context, req Request, policy isolation.Policy, prior priorNote, own string, log ports.Logger) *run.ReattestedNote {
	if !e.comparesReattested(req, policy) {
		return nil
	}
	// One rule: when the remote held a re-attested note before the gate,
	// every way out records something, judged or said why not.
	before := prior.remoteErr == nil && prior.remote != "" && e.noteReattested(ctx, req, prior.remote)
	rec := e.compareWith(ctx, req, policy, prior, own, before)
	if rec == nil {
		return nil
	}
	log.Info("compared the remote's re-attested note with this gate; the gate decided",
		"note", rec.Note, "would_stand", rec.Accepted, "why", rec.Reason)
	return rec
}

// compareWith is compareReattested's judgment; before tells that the
// remote's note before the gate was a re-attestation.
func (e *Engine) compareWith(ctx context.Context, req Request, policy isolation.Policy, prior priorNote, own string, before bool) *run.ReattestedNote {
	notJudged := func(note, why string) *run.ReattestedNote {
		return &run.ReattestedNote{Note: note, Reason: why + ": not judged"}
	}
	theirs, err := e.Republisher.RemoteNote(ctx, req.Dir, remoteOf(req), req.SHA)
	switch {
	case (err != nil || theirs == "") && !before:
		return nil
	case err != nil:
		return notJudged(prior.remote, "the remote's note could not be read after this gate")
	case theirs == "":
		return notJudged(prior.remote, "the remote's note is gone since this gate began")
	}
	// The gate's own push may have replaced the remote's note with the box's
	// full note, which may take a re-attestation's place: then the note the
	// remote held before the gate is the one judged, and recorded. own is
	// the note this run's gate wrote, as the run confirmed it; "" when it
	// confirmed none.
	replaced := before && prior.remote != theirs && own != "" && own == theirs && own != prior.id
	subject := theirs
	if replaced {
		subject = prior.remote
	}
	if !before && !e.noteReattested(ctx, req, subject) {
		return nil
	}
	var rec *run.ReattestedNote
	switch {
	case prior.remoteErr != nil:
		return notJudged(theirs, "the remote's note before this gate could not be read")
	case prior.remote == "":
		return notJudged(theirs, "the note arrived during this gate")
	case prior.remote != theirs && !replaced:
		return notJudged(theirs, "the remote's note changed during this gate")
	case replaced:
		if rec = e.judgeReattested(ctx, req, policy, prior, subject); rec != nil {
			rec.Reason += "; this gate's own note has since taken its place on the remote"
		}
	default:
		if rec = e.judgeReattested(ctx, req, policy, prior, theirs); rec != nil && rec.Verified && !e.remoteStillHolds(ctx, req, theirs) {
			rec.Verified, rec.Accepted, rec.Reason = false, false, "the remote's note changed while it was checked"
		}
	}
	if rec == nil && before {
		return notJudged(subject, "the note could not be judged")
	}
	return rec
}

// judgeReattested judges note, the remote's, as a re-attestation, by the
// rules under which accept lets it stand in: verified against the watched
// branch's tip as the forge gives it, then every doubt (reattestDoubt).
// Nil when it is no re-attestation. compare and accept share it.
func (e *Engine) judgeReattested(ctx context.Context, req Request, policy isolation.Policy, prior priorNote, note string) *run.ReattestedNote {
	based, _ := e.NoteVerifier.(ports.BasedNoteVerifier)
	remote, branch := watched(req.Pipeline)
	// The branch by its name: the clone tracks it as refs/remotes/<remote>/<name>.
	branch = strings.TrimPrefix(branch, "refs/heads/")
	base := ports.NoteBase{Remote: remote, Branch: branch}
	tipWhy := "the box has no forge to ask where the watched branch stands"
	if e.Forge != nil {
		if tip, err := e.Forge.BranchTip(ctx, branch); err == nil && fullCommitID(tip) {
			base.Tip, tipWhy = tip, ""
		} else {
			tipWhy = "the watched branch's tip could not be read from the forge"
		}
	}
	// The note was told as a re-attestation by its own bytes already: it
	// is recorded whatever its verification says, a failure included.
	v := based.VerifyNoteOn(ctx, req.Dir, req.SHA, note, policy, base)
	// Verified only with a source kiln could read: one it can't is never
	// eligible for anything.
	verified := v.Skip() && fullCommitID(v.ReattestedFrom)
	rec := &run.ReattestedNote{Note: note, From: v.ReattestedFrom, Verified: verified, Accepted: verified, Reason: v.Reason}
	if v.Skip() && !verified {
		rec.Reason = "the note's source commit can't be read"
	}
	if tipWhy != "" {
		// Verified only as accept verifies: against the forge's tip.
		rec.Verified, rec.Accepted, rec.Reason = false, false, tipWhy
		return rec
	}
	if !rec.Accepted {
		return rec
	}
	why := tipWhy
	if why == "" {
		why = e.reattestDoubt(ctx, req, prior, note, rec.From)
	}
	if why != "" {
		rec.Accepted, rec.Reason = false, why
	}
	return rec
}

// reattestDoubt is why a verified re-attested note still may not stand in,
// "" when nothing is in doubt: the one place that decides, besides the
// note's own verification. The forge's green check on the merge's parent
// is what lets a note through.
func (e *Engine) reattestDoubt(ctx context.Context, req Request, prior priorNote, note, from string) string {
	switch {
	case !req.ownPlan:
		return "the commit's own plan does not provably govern this run: a full gate is required"
	case !fullCommitID(from):
		return "kiln could not read which commit the note re-attests"
	case req.Retry != nil:
		return "the operator asked for the gate"
	case prior.err != nil:
		return "the box's own note could not be read"
	case prior.adoptErr != nil:
		return "the remote's note could not be brought in"
	case prior.id != "" && prior.id != note:
		return "the box holds another note for the commit"
	case strings.HasPrefix(req.Pipeline.Watch.Ref, "refs/"):
		return "the plan names its watched branch in full: a full gate is required"
	case slices.Contains(req.Pipeline.Steps(req.Event.String()), config.StepPublish):
		return "the plan publishes from this branch: a full gate is required"
	}
	if why := e.failedBefore(ctx, req); why != "" {
		return why
	}
	if posts, err := e.Republisher.WardenPostsStatus(ctx, req.Dir, req.SHA); err != nil || posts {
		// Its gate posts that status; no note may skip it.
		return "warden posts its own status for this commit, or it can't be told: a full gate is required"
	}
	// The forge alone says whether the branch is green: a red full run
	// leaves a red parent, so the next merge gates in full.
	if e.Forge == nil {
		return "the box has no forge to ask for the parent's gate"
	}
	if green, why := e.Forge.GateGreen(ctx, req.Dir, req.SHA); !green {
		return why + ": a full gate is required"
	}
	return ""
}

// fullCommitID is a 40-character lower-case hexadecimal commit id.
func fullCommitID(id string) bool {
	if len(id) != 40 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// acceptReattested lets the remote's re-attested note stand in for the
// gate, under accept: the note as read before the gate, judged as compare
// judges it. Anything in doubt is false, and the full gate runs.
func (e *Engine) acceptReattested(ctx context.Context, req Request, policy isolation.Policy, prior priorNote, log ports.Logger) (ownNote, bool) {
	if !e.ReattestedAccept || !e.comparesReattested(req, policy) || prior.remoteErr != nil || prior.remote == "" {
		return ownNote{}, false
	}
	if !e.noteReattested(ctx, req, prior.remote) {
		return ownNote{}, false
	}
	rec := e.judgeReattested(ctx, req, policy, prior, prior.remote)
	refused := func(why string) (ownNote, bool) {
		rec.Accepted = false
		if why != "" {
			rec.Reason = why
		}
		return ownNote{reattested: rec}, false
	}
	switch {
	case rec == nil:
		return ownNote{}, false
	case !rec.Accepted:
		return refused("")
	case !e.remoteStillHolds(ctx, req, prior.remote):
		rec.Verified = false
		return refused("the remote's note changed while it was checked: a full gate is required")
	}
	// The box's own note as read before the gate, still: changed meanwhile,
	// the full gate runs.
	if now, err := e.Republisher.LocalNote(ctx, req.Dir, req.SHA); err != nil || now != prior.id {
		return refused("the box's own note changed while the note was checked: a full gate is required")
	}
	log.Info("a verified re-attested note stands in for the gate", "note", prior.remote, "from", rec.From)
	return ownNote{
		verdict: ports.ProvenanceResult{Decision: ports.DecisionSkipped,
			Reason: "a verified re-attested note stands in for the gate: " + rec.Reason},
		prior:      priorNote{id: prior.remote},
		confirmed:  true,
		reattested: rec,
	}, true
}

// failedBefore is why the commit's own record rules a stand-in out: any
// failed run of it on this ref, the gate or its publication, needs a full
// gate again. The record may only refuse; one that can't be read refuses.
func (e *Engine) failedBefore(ctx context.Context, req Request) string {
	if e.Store == nil {
		return "the box keeps no record of its runs: a full gate is required"
	}
	runs, err := e.Store.List()
	if err != nil {
		return "the box could not read its runs: a full gate is required"
	}
	for _, r := range runs {
		if r != nil && r.SHA == req.SHA && r.Ref == req.Ref && r.Phase == run.PhaseFailed {
			return "this commit failed on this branch before: a full gate is required"
		}
	}
	// The parent's last run here too: a red the forge never got to hear of.
	if e.Forge == nil {
		return "the box has no forge to read the commit's parent from: a full gate is required"
	}
	parent, err := e.Forge.FirstParent(ctx, req.Dir, req.SHA)
	if err != nil {
		return "the commit's first parent could not be read: a full gate is required"
	}
	var last *run.Run
	for _, r := range runs {
		if r == nil || r.SHA != parent || r.Ref != req.Ref || !r.Phase.Terminal() {
			continue
		}
		if last == nil || finished(r).After(finished(last)) {
			last = r
		}
	}
	if last != nil && last.Phase == run.PhaseFailed {
		return "the parent's last run on this branch failed: a full gate is required"
	}
	return ""
}

// ownPlan reports whether source says the commit's own plan governs: only
// then is the plan accept checks the one the commit would run.
func ownPlan(source *run.PipelineSource, sha string) bool {
	return source != nil && source.From == "commit "+sha
}

// noteReattested is the one place that says whether there is anything to
// compare or accept: the note's own bytes say it is a re-attestation. An
// ordinary note is never judged or recorded as one.
func (e *Engine) noteReattested(ctx context.Context, req Request, note string) bool {
	based, ok := e.NoteVerifier.(ports.BasedNoteVerifier)
	return ok && based.NoteReattested(ctx, req.Dir, note)
}
