package engine

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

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
//     pinned signer, scope, commit-scoped steps. kiln checks the trees
//     again itself, from verified commit objects (SameTree, #241): warden
//     reads the clone, where an untrusted run can substitute this commit's
//     object with one naming the proven commit's tree.
//   - The reuse rests on one note object, as a skip of the commit's own
//     note does (#199, #210): the proven commit's note the box held before
//     warden verified it, still held after, verified itself as that exact
//     object (#213), and held by the remote too.
//     Kiln learns which commit warden lends the proof from only from a
//     first verify, so it reads that commit's note and verifies again,
//     pinned to that object (#239, warden verify --note-object): warden's
//     tree-scope checks (tree, fingerprint, runner, commit-scoped steps)
//     then judge the object the reuse rests on, not whatever the notes ref
//     names while warden runs. The second verify is the one the reuse rests
//     on, and it must name that object back. A warden that cannot pin lends
//     nothing, and the gate runs.
//   - Several commits can share the tree, and warden lends the first that
//     qualifies (#216). One whose note the remote does not hold, or holds
//     in another version, cannot back a reuse; it is excluded and warden is
//     asked again, so a published proof of the same tree can stand instead.
//     Only that is skipped: anything else that goes wrong with a candidate
//     ends the search. With a warden that has no --exclude, kiln's adapter
//     answers the second ask with a refusal and never sends the flag, so the
//     first candidate decides, as before.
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
	remote, branch := watched(req.Pipeline)
	since := e.pushBefore(ctx, req, log)
	lent, why := e.borrow(ctx, req, policy, lender{
		verify: func(exclude []string, note string) ports.ProvenanceResult {
			return e.TreeProofs.Verify(ctx, req.Dir, req.SHA, runner, exclude, note, remote, branch, since)
		},
		// warden compares the trees as the clone shows them; kiln compares
		// them as the verified commit objects name them (#241).
		check: func(proven string) string {
			return e.TreeProofs.SameTree(ctx, req.Dir, req.SHA, proven)
		},
	})
	if why != "" {
		return withKeyReason(exact, "tree key", why), runner
	}
	return lent, runner
}

// lender is a proof key that lends another commit's proof: the tree key or
// the equivalent key. verify asks warden, excluding the candidates kiln
// ruled out, and judging only the pinned note object when note is set
// (#239); check, when set, is kiln's own judgement of the candidate warden
// lent, "" when it may stand.
type lender struct {
	verify func(exclude []string, note string) ports.ProvenanceResult
	check  func(proven string) string
}

// borrow looks for another commit's proof that stands for this one through
// l. It returns the verdict when one does, otherwise why not; a refusal is
// the caller's to turn into a gate run.
func (e *Engine) borrow(ctx context.Context, req Request, policy isolation.Policy, l lender) (ports.ProvenanceResult, string) {
	first := l.verify(nil, "")
	if !first.Skip() {
		return ports.ProvenanceResult{}, first.Reason
	}
	if why := e.treeReuseRefusal(ctx, req, policy); why != "" {
		return ports.ProvenanceResult{}, why
	}
	if e.Republisher == nil {
		return ports.ProvenanceResult{}, "kiln cannot read which note of " + run.ShortSHA(first.ProvenCommit) + " warden verified"
	}
	var excluded, passed []string
	for {
		lent, why, next := e.lend(ctx, req, policy, l, first.ProvenCommit, excluded)
		if why == "" {
			return lent, ""
		}
		passed = append(passed, why)
		if !next || len(excluded)+1 >= maxTreeCandidates {
			return ports.ProvenanceResult{}, strings.Join(passed, "; ")
		}
		excluded = append(excluded, first.ProvenCommit)
		first = l.verify(excluded, "")
		switch {
		case !first.Skip():
			return ports.ProvenanceResult{}, strings.Join(append(passed, first.Reason), "; ")
		case slices.Contains(excluded, first.ProvenCommit):
			return ports.ProvenanceResult{}, strings.Join(append(passed,
				"warden lent "+run.ShortSHA(first.ProvenCommit)+" although it was excluded"), "; ")
		}
	}
}

// maxTreeCandidates bounds how many tree-identical proofs one run tries:
// each costs two warden verifies, and a tree proven that often without a
// published note is better served by one gate run.
const maxTreeCandidates = 8

// lend decides whether the proof of proven, which warden lent under
// excluded, stands for this commit. It returns the verdict when it does.
// Otherwise it returns why not, and whether that is a fault of this
// candidate alone (its note is not the one the remote holds), so the search
// may go on without it; anything else ends the search.
func (e *Engine) lend(
	ctx context.Context, req Request, policy isolation.Policy, l lender, proven string, excluded []string,
) (ports.ProvenanceResult, string, bool) {
	before, err := e.Republisher.LocalNote(ctx, req.Dir, proven)
	if err != nil || before == "" {
		return ports.ProvenanceResult{}, "the box holds no note for " + run.ShortSHA(proven) + " to lend its proof", false
	}
	// The verify the reuse rests on judges before itself (#239): warden
	// reads that object, not the notes ref, and names it back.
	lent := l.verify(excluded, before)
	if !lent.Skip() || lent.ProvenCommit != proven {
		why := "the proof of " + run.ShortSHA(proven) + " in note " + before + " did not stand on a second verify"
		if lent.Reason != "" && !lent.Skip() {
			why += ": " + lent.Reason
		}
		return ports.ProvenanceResult{}, why, false
	}
	if lent.ProvenNote != before {
		return ports.ProvenanceResult{}, "warden judged note " + lent.ProvenNote + " of " + run.ShortSHA(proven) +
			", not " + before + ", the one the box holds", false
	}
	if after, err := e.Republisher.LocalNote(ctx, req.Dir, proven); err != nil || after != before {
		return ports.ProvenanceResult{}, "the box's note for " + run.ShortSHA(proven) + " changed while it was verified", false
	}
	// kiln's own judgement of the candidate ends the search when it refuses,
	// by design. For the equivalent key every candidate warden may lend has
	// this commit's tree and ordered parents, and the base check is about
	// this commit alone, so the next candidate would be refused the same
	// way: a refusal here is kiln and warden disagreeing about the commit,
	// not a fault of this candidate, and the gate settles it.
	if l.check != nil {
		if why := l.check(proven); why != "" {
			return ports.ProvenanceResult{}, why, false
		}
	}
	// warden read the box's notes ref, which can name another object while
	// it runs and name this one again by the time it is read (#213). The
	// object the reuse rests on is verified itself: signed by a pinned key,
	// for exactly the proven commit, full scope.
	if e.NoteVerifier == nil {
		return ports.ProvenanceResult{}, "no verifier for one exact note is configured", false
	}
	if v := e.NoteVerifier.VerifyNote(ctx, req.Dir, proven, before, policy); !v.Skip() {
		return ports.ProvenanceResult{}, "the box's note " + before + " for " + run.ShortSHA(proven) +
			" does not verify as that object: " + v.Reason, false
	}
	if why, next := e.provenNoteRefusal(ctx, req, policy, proven, before); why != "" {
		return ports.ProvenanceResult{}, why, next
	}
	return lent, "", false
}

// treeReuseRefusal says why no proof of another commit may stand for this
// one, whatever warden says of it, or "" when one may.
func (e *Engine) treeReuseRefusal(ctx context.Context, req Request, policy isolation.Policy) string {
	if e.Republisher == nil {
		return "cannot tell whether warden posts its own status for this commit"
	}
	if posts, err := e.Republisher.WardenPostsStatus(ctx, req.Dir, req.SHA); err != nil || posts {
		return "warden posts its own status for this commit, and posts none for a proof reused from another commit (#355)"
	}
	if e.expectsPublishedNote(policy) && e.lastFailedOnPublication(req) {
		return "the last run's note did not reach " + remoteOf(req) +
			": re-proving so warden publishes it and posts the gate's status"
	}
	return ""
}

// provenNoteRefusal says why the remote does not back the reuse: it must
// hold exactly note, the proven commit's note this box verified, or nobody
// else could check the claim. "" when it does. The flag is true when the
// remote answered and this candidate's note is simply not the published one,
// so another candidate may still be: not for a failed ask, and not for a
// checkout with no remote, where no candidate can ever be published. That
// is where tree reuse is stricter than the commit's own note, which only
// warns on a local checkout (confirmGateNote).
func (e *Engine) provenNoteRefusal(ctx context.Context, req Request, policy isolation.Policy, proven, note string) (string, bool) {
	if !e.expectsPublishedNote(policy) {
		return "", false
	}
	held, err := e.remoteHoldsFor(ctx, req, proven, note)
	switch {
	case err != nil, held == noteNoRemote:
		return "the proof of " + run.ShortSHA(proven) + " is not confirmed on " + remoteOf(req) +
			", so nobody else could verify the reuse", false
	case held == noteAbsent:
		return "the proof of " + run.ShortSHA(proven) + " is not on " + remoteOf(req) +
			", so nobody else could verify the reuse", true
	case held == noteOther:
		return remoteOf(req) + " holds a different note for " + run.ShortSHA(proven) +
			" than the one this box verified", true
	}
	return "", false
}

// maxTreeReason bounds the tree key's part of a reason. It joins one reason
// per candidate tried, each of which can list every refusal warden gave, and
// it ends up in the prove check's summary and the log.
const maxTreeReason = 2048

// withKeyReason adds why a proof key lent nothing to the exact verdict's
// reason, which the prove check shows.
func withKeyReason(exact ports.ProvenanceResult, key, why string) ports.ProvenanceResult {
	exact.Reason += "; " + key + ": " + cut(why, maxTreeReason)
	return exact
}

// cut shortens s to at most limit bytes, on a rune boundary, and marks the
// cut with an ellipsis.
func cut(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const ellipsis = "…"
	end := limit - len(ellipsis)
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + ellipsis
}

// pushBefore is what the forge recorded the push of req.SHA to req.Ref
// measured from: its before (#279). The tree key measures the push diff from
// it, and so resolves the effective policy from it. It is the forge's own
// record, which no run on the box can write; the run ledger, in the clone,
// is not read for it. "" when the forge cannot be asked, holds no such push,
// or does not answer: the push base then comes from history alone
// (provenance.pushBaseOf), and is bounded the same way either way. That is
// said at Info with why, so an operator can see which base a run used
// (#282).
func (e *Engine) pushBefore(ctx context.Context, req Request, log ports.Logger) string {
	fromHistory := func(why string) string {
		log.Info(pushBaseFromHistory, "ref", req.Ref, "why", why)
		return ""
	}
	if e.Pushes == nil {
		return fromHistory("no forge to ask: no GitHub token, or not a GitHub repository")
	}
	if req.Ref == "" {
		return fromHistory("the run names no ref to ask the forge about")
	}
	before, ok, err := e.Pushes.PushBefore(ctx, req.Ref, req.SHA)
	if err != nil {
		return fromHistory(err.Error())
	}
	if !ok {
		return fromHistory("the forge records no push of this commit to the ref with a before: " +
			"not pushed there, or the push created the ref")
	}
	return before
}

// pushBaseFromHistory is the line a run logs when its tree key's push base
// comes from history and not from the forge's record of the push.
const pushBaseFromHistory = "the push base comes from history, not the forge's record of the push"
