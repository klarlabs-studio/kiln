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
//   - Then the two things a reuse cannot supply: warden's own commit status,
//     which only a gate run posts, and the proven commit's note on the
//     remote, without which nobody else can check the claim.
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
	if why := e.treeReuseRefusal(ctx, req, policy, tree.ProvenCommit); why != "" {
		return withTreeReason(exact, why), runner
	}
	return tree, runner
}

// treeReuseRefusal says why a proof warden accepted for this tree still may
// not stand for the commit, or "" when it may.
func (e *Engine) treeReuseRefusal(ctx context.Context, req Request, policy isolation.Policy, proven string) string {
	if e.Republisher == nil {
		return "cannot tell whether warden posts its own status for this commit"
	}
	if posts, err := e.Republisher.WardenPostsStatus(ctx, req.Dir, req.SHA); err != nil || posts {
		return "warden posts its own status for this commit, and only a gate run posts it"
	}
	if !e.expectsPublishedNote(req, policy) {
		return ""
	}
	published, err := e.Notes.Published(ctx, req.Dir, remoteOf(req), proven)
	if err != nil || !published {
		return "the proof of " + run.ShortSHA(proven) + " is not confirmed on " + remoteOf(req) +
			", so nobody else could verify the reuse"
	}
	return ""
}

func withTreeReason(exact ports.ProvenanceResult, why string) ports.ProvenanceResult {
	exact.Reason += "; tree key: " + why
	return exact
}
