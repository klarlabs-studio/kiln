package engine

import (
	"context"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// treeKey applies the proof key `tree` (#191, warden ADR 0010) to a run whose
// own note did not stand. It returns the verdict, and the runner identity the
// gate records its proof under if it runs: empty for the commit key.
//
// Every refusal, and every error on the way, is the exact verdict
// unchanged: the gate runs, which costs time and nothing else.
//
//   - Only a box that opted in (TreeProofs set), and only for a trusted
//     head. A fork's run neither reuses a proof nor records a reusable one;
//     its gate is not even signed with the box's key (package prove).
//   - A warden without tree proofs, or an identity that cannot be derived,
//     keeps the commit key for this run, record and reuse alike.
//   - warden decides the match: tree, policy, tools, platform, runner,
//     pinned signer, scope, commit-scoped steps.
//   - The reuse rests on one note object, as a skip of the commit's own
//     note does (#199, #210): the proven commit's note the box held before
//     warden verified it, still held after, and held by the remote too.
//     Kiln learns which commit warden lends the proof from only from a
//     first verify, so it reads that commit's note, verifies again, and
//     reads it once more: the second verify is the one the reuse rests on.
//   - Then the things a reuse cannot supply: warden's own commit status,
//     which only a gate run posts, and a recovery from a run whose note did
//     not reach the remote, which only a gate run completes.
func (e *Engine) treeKey(
	ctx context.Context, req Request, policy isolation.Policy, exact ports.ProvenanceResult, log ports.Logger,
) (ports.ProvenanceResult, string) {
	if e.TreeProofs == nil || !policy.Skip || req.Fork {
		return exact, ""
	}
	runner, err := e.TreeProofs.RunnerID(ctx, req.Pipeline, policy)
	if err != nil {
		log.Warn("tree-keyed proofs unavailable for this run; proving under the commit key", "err", err)
		return exact, ""
	}
	tree := e.TreeProofs.Verify(ctx, req.Dir, req.SHA, runner)
	if !tree.Skip() {
		return withTreeReason(exact, tree.Reason), runner
	}
	if why := e.treeReuseRefusal(ctx, req, policy); why != "" {
		return withTreeReason(exact, why), runner
	}
	proven := tree.ProvenCommit
	if e.Republisher == nil {
		return withTreeReason(exact, "kiln cannot read which note of "+run.ShortSHA(proven)+" warden verified"), runner
	}
	before, err := e.Republisher.LocalNote(ctx, req.Dir, proven)
	if err != nil || before == "" {
		return withTreeReason(exact, "the box holds no note for "+run.ShortSHA(proven)+" to lend its proof"), runner
	}
	tree = e.TreeProofs.Verify(ctx, req.Dir, req.SHA, runner)
	if !tree.Skip() || tree.ProvenCommit != proven {
		return withTreeReason(exact, "the proof of "+run.ShortSHA(proven)+" did not stand on a second verify"), runner
	}
	if after, err := e.Republisher.LocalNote(ctx, req.Dir, proven); err != nil || after != before {
		return withTreeReason(exact, "the box's note for "+run.ShortSHA(proven)+" changed while it was verified"), runner
	}
	if why := e.provenNoteRefusal(ctx, req, policy, proven, before); why != "" {
		return withTreeReason(exact, why), runner
	}
	return tree, runner
}

// treeReuseRefusal says why no proof of another commit may stand for this
// one, whatever warden says of it, or "" when one may.
func (e *Engine) treeReuseRefusal(ctx context.Context, req Request, policy isolation.Policy) string {
	if e.Republisher == nil {
		return "cannot tell whether warden posts its own status for this commit"
	}
	if posts, err := e.Republisher.WardenPostsStatus(ctx, req.Dir, req.SHA); err != nil || posts {
		return "warden posts its own status for this commit, and only a gate run posts it"
	}
	if e.expectsPublishedNote(req, policy) && e.lastFailedOnPublication(req) {
		return "the last run's note did not reach " + remoteOf(req) +
			": re-proving so warden publishes it and posts the gate's status"
	}
	return ""
}

// provenNoteRefusal says why the remote does not back the reuse: it must
// hold exactly note, the proven commit's note this box verified, or nobody
// else could check the claim. "" when it does.
func (e *Engine) provenNoteRefusal(ctx context.Context, req Request, policy isolation.Policy, proven, note string) string {
	if !e.expectsPublishedNote(req, policy) {
		return ""
	}
	held, err := e.remoteHoldsFor(ctx, req, proven, note)
	switch {
	case err != nil, held == noteAbsent, held == noteNoRemote:
		return "the proof of " + run.ShortSHA(proven) + " is not confirmed on " + remoteOf(req) +
			", so nobody else could verify the reuse"
	case held == noteOther:
		return remoteOf(req) + " holds a different note for " + run.ShortSHA(proven) +
			" than the one this box verified"
	}
	return ""
}

func withTreeReason(exact ports.ProvenanceResult, why string) ports.ProvenanceResult {
	exact.Reason += "; tree key: " + why
	return exact
}
