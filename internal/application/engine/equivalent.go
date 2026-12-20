package engine

import (
	"context"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// equivalentKey applies the proof key `equivalent` (#208, ADR 0016) to a run
// whose own note did not stand, and that the tree key did not settle: a
// trusted proof of the merge result an operator's warden gated with
// --merge-result stands for the commit update-branch made from the same head
// and base. Every refusal is the exact verdict, its reason extended, and the
// gate runs; the refusal is logged.
//
//   - Only a box that opted in (EquivalentProofs set), and only for a
//     trusted head. A fork's run never borrows a proof.
//   - warden decides the equivalence first (warden ADR 0012 §3): a pinned
//     signer, a full, local, undrifted run, the same tree and ordered
//     parents, a base on the default branch, no commit-scoped step.
//   - kiln then checks the merge itself (SameMerge): the same tree and the
//     same two parents in order, read from git with replace refs off, and a
//     base parent on the first-parent line of the watched branch as the
//     remote names it now, not as the clone does (#220). A warden bug or a stale
//     verify cannot lend a proof across another merge.
//   - The lent proof rests on one note object, as a tree reuse does: the
//     same search, exclusion and note binding (borrow).
func (e *Engine) equivalentKey(
	ctx context.Context, req Request, policy isolation.Policy, exact ports.ProvenanceResult, log ports.Logger,
) ports.ProvenanceResult {
	if e.EquivalentProofs == nil || !policy.Skip || req.Fork {
		return exact
	}
	remote, branch := watched(req.Pipeline)
	lent, why := e.borrow(ctx, req, policy, lender{
		verify: func(exclude []string, note string) ports.ProvenanceResult {
			return e.EquivalentProofs.Verify(ctx, req.Dir, req.SHA, exclude, note, remote, branch)
		},
		check: func(proven string) string {
			return e.EquivalentProofs.SameMerge(ctx, req.Dir, req.SHA, proven, remote, branch)
		},
	})
	if why != "" {
		log.Info("no merge-result proof stands for this commit; proving it", "why", cut(why, maxTreeReason))
		return withKeyReason(exact, "equivalent key", why)
	}
	return lent
}
