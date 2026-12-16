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
	return f.verdict
}

func reusable() *trees {
	return &trees{verdict: ports.ProvenanceResult{
		Decision: ports.DecisionSkipped, ProvenCommit: provenSHA,
		Reason: "the trusted proof of beef000 stands for abc1234",
	}}
}

// notesBySHA is a remote that holds notes for some commits, per commit.
type notesBySHA struct {
	published   map[string]bool
	postsStatus bool
	asked       []string
}

func (n *notesBySHA) Published(_ context.Context, _, _, sha string) (bool, error) {
	n.asked = append(n.asked, sha)
	return n.published[sha], nil
}
func (n *notesBySHA) LocalNote(context.Context, string, string) (string, error) {
	return "", errors.New("no note")
}
func (n *notesBySHA) PushNote(context.Context, string, string, string, string) error {
	return errors.New("no push")
}
func (n *notesBySHA) RemoteNoteMatches(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}
func (n *notesBySHA) WardenPostsStatus(context.Context, string, string) (bool, error) {
	return n.postsStatus, nil
}

// treeHarness is a box with KILN_PROOF_KEY=tree whose remote holds the
// proven commit's note.
func treeHarness(t *testing.T, tp *trees) (*harness, *notesBySHA) {
	t.Helper()
	h := newHarness(t)
	notes := &notesBySHA{published: map[string]bool{provenSHA: true}}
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
	notes.published[sha] = true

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
	notes.published[provenSHA] = false
	notes.published[sha] = true // the gate's own note, once it runs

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
