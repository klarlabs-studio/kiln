package engine

import (
	"context"
	"errors"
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
	// during runs inside the given verify (1-based), as warden reads notes.
	during func(verify int)
}

func (f *trees) RunnerID(context.Context, config.Pipeline, isolation.Policy) (string, error) {
	f.ids++
	if f.runnerErr != nil {
		return "", f.runnerErr
	}
	return runnerID, nil
}

func (f *trees) Verify(_ context.Context, _, _, runner string) ports.ProvenanceResult {
	f.verifies++
	f.verifiedRunner = runner
	if f.during != nil {
		f.during(f.verifies)
	}
	return f.verdict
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
}

func (n *notesBySHA) Published(_ context.Context, _, _, sha string) (bool, error) {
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
