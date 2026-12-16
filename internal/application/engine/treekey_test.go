package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/checks"
)

const (
	provenSHA = "beef0000beef0000beef0000beef0000beef0000"
	runnerID  = "kiln-runner-v1:sha256:feed"
)

// trees is a box's tree-keyed verifier: the identity it derives and the
// verdict warden would give.
type trees struct {
	runnerErr      error
	verdict        ports.ProvenanceResult
	ids, verifies  int
	verifiedRunner string
	// excluded is the exclusion list of every verify, in order.
	excluded [][]string
	// candidates, when set, are the tree-identical proofs warden considers,
	// in notes order; it lends the first that is neither excluded nor
	// refused, as warden verify --exclude does (kiln#216). verdict is then
	// unused.
	candidates []candidate
	// noExclude is a warden without --exclude (before kiln#216).
	noExclude bool
	// during runs inside the given verify (1-based), as warden reads notes.
	during func(verify int)
}

// candidate is a tree-identical proof; refused is warden's reason not to
// lend it, "" when it qualifies.
type candidate struct {
	sha, refused string
}

func (f *trees) RunnerID(context.Context, config.Pipeline, isolation.Policy) (string, error) {
	f.ids++
	if f.runnerErr != nil {
		return "", f.runnerErr
	}
	return runnerID, nil
}

func (f *trees) Verify(_ context.Context, _, _, runner string, exclude []string) ports.ProvenanceResult {
	f.verifies++
	f.verifiedRunner = runner
	f.excluded = append(f.excluded, slices.Clone(exclude))
	if f.during != nil {
		f.during(f.verifies)
	}
	if f.candidates == nil {
		return f.verdict
	}
	if len(exclude) > 0 && f.noExclude {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "warden cannot exclude a candidate"}
	}
	var why []string
	for _, c := range f.candidates {
		switch {
		case slices.Contains(exclude, c.sha):
			why = append(why, c.sha[:7]+": excluded by the caller")
		case c.refused != "":
			why = append(why, c.sha[:7]+": "+c.refused)
		default:
			return ports.ProvenanceResult{Decision: ports.DecisionSkipped, ProvenCommit: c.sha, Reason: "the trusted proof of " + c.sha[:7]}
		}
	}
	return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: strings.Join(why, " | ")}
}

func reusable() *trees {
	return &trees{verdict: ports.ProvenanceResult{
		Decision: ports.DecisionSkipped, ProvenCommit: provenSHA,
		Reason: "the trusted proof of beef000 stands for abc1234",
	}}
}

// notesBySHA is a box's and its remote's note objects, per commit.
type notesBySHA struct {
	local, remote map[string]string
	postsStatus   bool
	// noRemote is a checkout with no remote at all.
	noRemote bool
}

func (n *notesBySHA) Published(_ context.Context, _, _, sha string) (bool, error) {
	if n.noRemote {
		return false, ports.ErrNoRemote
	}
	return n.remote[sha] != "", nil
}
func (n *notesBySHA) LocalNote(_ context.Context, _, sha string) (string, error) {
	return n.local[sha], nil
}
func (n *notesBySHA) PushNote(context.Context, string, string, string, string) error {
	return errors.New("no push")
}
func (n *notesBySHA) RemoteNoteMatches(_ context.Context, _, _, sha, note string) (bool, error) {
	return n.remote[sha] == note, nil
}
func (n *notesBySHA) RemoteNote(_ context.Context, _, _, sha string) (string, error) {
	return n.remote[sha], nil
}
func (n *notesBySHA) WardenPostsStatus(context.Context, string, string) (bool, error) {
	return n.postsStatus, nil
}

// treeHarness is a box with KILN_PROOF_KEY=tree that holds the proven
// commit's note, as its remote does.
func treeHarness(t *testing.T, tp *trees) (*harness, *notesBySHA) {
	t.Helper()
	h := newHarness(t)
	notes := &notesBySHA{
		local:  map[string]string{provenSHA: "note-p"},
		remote: map[string]string{provenSHA: "note-p"},
	}
	h.engine.Notes, h.engine.Republisher = notes, notes
	h.engine.TreeProofs = tp
	return h, notes
}

func proveOnly(t *testing.T, event isolation.Event, fork bool, ref string) Request {
	t.Helper()
	r := req(t, event, fork, ref)
	r.Pipeline.On.Push = []config.Step{config.StepProve}
	return r
}

func TestAnIdenticalTreeReusesItsProofAndNamesIt(t *testing.T) {
	tp := reusable()
	h, _ := treeHarness(t, tp)

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.proved != 0 {
		t.Fatalf("the gate ran %d times; the proof of %s covers this tree", h.proved, provenSHA)
	}
	if !r.Skipped || r.ProvenBy != provenSHA {
		t.Errorf("ledger: skipped=%v proven_by=%q, want the reuse recorded apart", r.Skipped, r.ProvenBy)
	}
	if tp.verifiedRunner != runnerID {
		t.Errorf("verified under runner %q, want the box's identity", tp.verifiedRunner)
	}
	conclusion, _ := h.checks.Conclusions(ports.NameProve)
	title := lastTitle(h.checks, ports.NameProve)
	if conclusion != ports.ConclusionSuccess || !strings.Contains(title, run.ShortSHA(provenSHA)) {
		t.Errorf("prove check %s %q: want success naming the proven commit", conclusion, title)
	}
	stored, err := h.store.Get(r.ID)
	if err != nil || stored.ProvenBy != provenSHA {
		t.Errorf("the reuse is not in the ledger: %+v %v", stored, err)
	}
}

func TestARefusedTreeProofRunsTheGateUnderTheTreeKey(t *testing.T) {
	tp := &trees{verdict: ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "fingerprint differs: runner"}}
	h, _ := treeHarness(t, tp)

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if h.lastProve.TreeRunner != runnerID {
		t.Errorf("the gate recorded no tree scope (runner %q): the next identical tree reruns too", h.lastProve.TreeRunner)
	}
}

func TestTheCommitKeyIsTheDefault(t *testing.T) {
	h := newHarness(t)
	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if h.lastProve.TreeRunner != "" {
		t.Errorf("a box without KILN_PROOF_KEY=tree asked for a tree scope")
	}
}

func TestAWardenWithoutTreeProofsFallsBackToTheCommitKey(t *testing.T) {
	tp := reusable()
	tp.runnerErr = errors.New("warden has no tree-scoped proofs")
	h, _ := treeHarness(t, tp)

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if tp.verifies != 0 || h.lastProve.TreeRunner != "" {
		t.Errorf("tree key used without warden support: verifies=%d runner=%q", tp.verifies, h.lastProve.TreeRunner)
	}
}

func TestAForkNeitherReusesNorRecordsATreeProof(t *testing.T) {
	tp := reusable()
	h, _ := treeHarness(t, tp)

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPullRequest, true, prRef))
	h.assertGated(t, r, err)
	if tp.ids != 0 || tp.verifies != 0 || h.lastProve.TreeRunner != "" {
		t.Errorf("a fork touched the tree key: ids=%d verifies=%d runner=%q", tp.ids, tp.verifies, h.lastProve.TreeRunner)
	}
}

func TestTheCommitsOwnNoteComesFirst(t *testing.T) {
	tp := reusable()
	h, notes := treeHarness(t, tp)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "own note"}
	notes.local[sha], notes.remote[sha] = "own", "own"

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil || h.proved != 0 || tp.verifies != 0 || r.ProvenBy != "" {
		t.Errorf("err=%v proved=%d tree verifies=%d proven_by=%q: the exact note must settle it", err, h.proved, tp.verifies, r.ProvenBy)
	}
}

func TestNoTreeReuseWhereWardenPostsItsOwnStatus(t *testing.T) {
	// warden posts its status only from a run in which it pushed the note:
	// reused, the status branch protection waits on would never come.
	h, notes := treeHarness(t, reusable())
	notes.postsStatus = true

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
}

func TestNoTreeReuseOfAProofNobodyElseCanVerify(t *testing.T) {
	h, notes := treeHarness(t, reusable())
	delete(notes.remote, provenSHA)

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
}

func TestNoTreeReuseWhenTheRemoteHoldsAnotherNoteForTheProvenCommit(t *testing.T) {
	// The proven commit gated twice (#210): the remote holds the first,
	// untree-scoped note; the box holds the second, which warden verified.
	// Nobody could reproduce the reuse from the remote.
	h, notes := treeHarness(t, reusable())
	notes.remote[provenSHA] = "note-p-first"

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
}

func TestNoTreeReuseWhenTheProvenNoteChangesDuringVerify(t *testing.T) {
	tp := reusable()
	h, notes := treeHarness(t, tp)
	tp.during = func(verify int) {
		if verify == 2 {
			notes.local[provenSHA] = "note-p-replaced"
		}
	}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
}

func TestNoTreeReuseWhenTheBoxHoldsNoNoteForTheProvenCommit(t *testing.T) {
	h, notes := treeHarness(t, reusable())
	delete(notes.local, provenSHA)

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
}

func TestNoTreeReuseWhileRecoveringFromAnUnpublishedNote(t *testing.T) {
	// Only a gate run publishes the note and posts warden's status, as for
	// the commit's own note (confirmSkip).
	h, _ := treeHarness(t, reusable())
	failed := run.New(sha, "refs/heads/main", "push", false, "")
	failed.Phase, failed.Cause = run.PhaseFailed, run.CauseProvenance
	if err := h.store.Save(failed); err != nil {
		t.Fatal(err)
	}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
}

// Two commits share this commit's tree; warden lends the first (#216).
const (
	firstSHA  = "f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1"
	secondSHA = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"
)

// twoCandidates is a box with two tree-identical proofs, both on the box and
// neither on the remote yet. warden lends the first; it refuses the second
// for secondRefused, or lends it too when that is "".
func twoCandidates(t *testing.T, secondRefused string) (*harness, *notesBySHA, *trees) {
	t.Helper()
	tp := &trees{candidates: []candidate{{sha: firstSHA}, {sha: secondSHA, refused: secondRefused}}}
	h, notes := treeHarness(t, tp)
	notes.local = map[string]string{firstSHA: "note-1", secondSHA: "note-2"}
	notes.remote = map[string]string{}
	return h, notes, tp
}

// #216: the first candidate's note never reached the remote (a local proof,
// a failed push). It is skipped, and the published second one stands.
func TestAnUnpublishedFirstCandidateGivesWayToAPublishedOne(t *testing.T) {
	h, notes, tp := twoCandidates(t, "")
	notes.remote[secondSHA] = "note-2"

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.proved != 0 || !r.Skipped || r.ProvenBy != secondSHA {
		t.Fatalf("proved=%d skipped=%v proven_by=%q; want the published proof of %s to stand",
			h.proved, r.Skipped, r.ProvenBy, secondSHA[:7])
	}
	if title := lastTitle(h.checks, ports.NameProve); !strings.Contains(title, run.ShortSHA(secondSHA)) {
		t.Errorf("prove check %q does not name the commit whose proof stood", title)
	}
	// The reuse rests on a verify that excluded the unpublished candidate,
	// asked twice under the same exclusion, as for a single candidate.
	last := tp.excluded[len(tp.excluded)-2:]
	for _, ex := range last {
		if !slices.Equal(ex, []string{firstSHA}) {
			t.Errorf("verifies the reuse rests on excluded %v, want [%s]", tp.excluded, firstSHA[:7])
		}
	}
}

func TestNoPublishedCandidateRunsTheGate(t *testing.T) {
	h, _, tp := twoCandidates(t, "")

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if h.lastProve.TreeRunner != runnerID {
		t.Errorf("the gate recorded no tree scope (runner %q)", h.lastProve.TreeRunner)
	}
	if got := tp.excluded[len(tp.excluded)-1]; !slices.Equal(got, []string{firstSHA, secondSHA}) {
		t.Errorf("the last verify excluded %v; want both unpublished candidates", got)
	}
}

// The published candidate is not this runner's: warden refuses it, so the
// unpublished one was the only match, and the gate runs.
func TestARunnerMismatchOnThePublishedCandidateRunsTheGate(t *testing.T) {
	h, notes, tp := twoCandidates(t, "fingerprint differs: runner")
	notes.remote[secondSHA] = "note-2"

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if got := tp.excluded[len(tp.excluded)-1]; !slices.Equal(got, []string{firstSHA}) {
		t.Errorf("the last verify excluded %v; want the unpublished candidate, leaving warden the published one to refuse", got)
	}
}

// A warden before kiln#216 cannot skip a candidate: the first one decides,
// as before.
func TestAWardenThatCannotExcludeStopsAtTheFirstCandidate(t *testing.T) {
	h, notes, tp := twoCandidates(t, "")
	tp.noExclude = true
	notes.remote[secondSHA] = "note-2"

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
}

// The remote holds another note for the first candidate (#210): the box's
// is not the published one, so it is skipped like an unpublished one.
func TestACandidateWhoseRemoteNoteDiffersIsSkipped(t *testing.T) {
	h, notes, _ := twoCandidates(t, "")
	notes.remote[firstSHA] = "note-1-other"
	notes.remote[secondSHA] = "note-2"

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil || h.proved != 0 || r.ProvenBy != secondSHA {
		t.Fatalf("err=%v proved=%d proven_by=%q; want the proof of %s", err, h.proved, r.ProvenBy, secondSHA[:7])
	}
}

// The reuse rests on the second verify of a pair. One that names another
// commit than the first (notes changed in between) lends nothing.
func TestTwoVerifiesNamingDifferentCommitsRunTheGate(t *testing.T) {
	tp := reusable()
	h, notes := treeHarness(t, tp)
	notes.local[secondSHA], notes.remote[secondSHA] = "note-2", "note-2"
	tp.during = func(verify int) {
		if verify == 2 {
			tp.verdict.ProvenCommit = secondSHA
		}
	}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if tp.verifies != 2 {
		t.Errorf("verified %d times; a pair that disagrees ends the search", tp.verifies)
	}
}

// Tree reuse needs a remote: only a published note lets anyone else check
// the claim. The exact key only warns on a local checkout; this refuses.
func TestNoTreeReuseWithoutARemote(t *testing.T) {
	h, notes := treeHarness(t, reusable())
	notes.noRemote = true

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
}

func (h *harness) assertGated(t *testing.T, r *run.Run, err error) {
	t.Helper()
	if h.proved != 1 {
		t.Fatalf("the gate ran %d times, want once (err %v)", h.proved, err)
	}
	if r != nil && (r.Skipped || r.ProvenBy != "") {
		t.Errorf("a gated run recorded as reused: skipped=%v proven_by=%q", r.Skipped, r.ProvenBy)
	}
}

func lastTitle(c *checks.Recording, name string) string {
	for i := len(c.Events) - 1; i >= 0; i-- {
		if e := c.Events[i]; e.Name == name && !e.Started {
			return e.Title
		}
	}
	return ""
}
