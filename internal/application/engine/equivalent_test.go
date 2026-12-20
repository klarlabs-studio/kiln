package engine

import (
	"context"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// mergeResultSHA is M′, the merge result an operator's warden gated with
// --merge-result (warden ADR 0012); the run's own commit (sha) is the merge
// GitHub's update-branch made from the same head and base (kiln ADR 0016).
const mergeResultSHA = "f00d0000f00d0000f00d0000f00d0000f00d0000"

// equivalents is a box's equivalence verifier: the verdict warden would
// give, and the answer of kiln's own merge check.
type equivalents struct {
	verdict  ports.ProvenanceResult
	verifies int
	excluded [][]string
	// watched is the remote and branch of every verify (#269).
	watched []string
	// candidates, when set, are the same-merge proofs warden considers, in
	// notes order, lent as warden verify --exclude does; verdict is unused.
	candidates []candidate
	// mergeRefusal is kiln's own check's answer: "" when sha and the proven
	// commit are the same merge of the watched branch.
	mergeRefusal string
	merges       []string // "sha proven remote branch" per check
	// pins and judged are as for trees: the note each verify pinned, and
	// warden's verdict on a pinned object (#239).
	pins   []string
	judged map[string]ports.ProvenanceResult
}

func (f *equivalents) Verify(_ context.Context, _, _ string, exclude []string, note, remote, branch string) ports.ProvenanceResult {
	f.pins = append(f.pins, note)
	f.watched = append(f.watched, remote+" "+branch)
	v := f.verify(exclude)
	if note == "" || !v.Skip() {
		return v
	}
	if f.judged != nil {
		v = f.judged[note]
	}
	if v.Skip() {
		v.ProvenNote = note
	}
	return v
}

// verify is warden's unpinned verdict.
func (f *equivalents) verify(exclude []string) ports.ProvenanceResult {
	f.verifies++
	f.excluded = append(f.excluded, slices.Clone(exclude))
	if f.candidates == nil {
		return f.verdict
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

func (f *equivalents) SameMerge(_ context.Context, _, sha, proven, remote, branch string) string {
	f.merges = append(f.merges, strings.Join([]string{sha, proven, remote, branch}, " "))
	return f.mergeRefusal
}

func lendable() *equivalents {
	return &equivalents{verdict: ports.ProvenanceResult{
		Decision: ports.DecisionSkipped, ProvenCommit: mergeResultSHA,
		Reason: "the trusted proof of f00d000 stands for abc1234 (proof key: equivalent)",
	}}
}

// equivHarness is a box with KILN_PROOF_KEY=equivalent that holds M′'s
// note, as its remote does, and records its log.
func equivHarness(t *testing.T, eq *equivalents) (*harness, *notesBySHA, recordingLog) {
	t.Helper()
	h := newHarness(t)
	notes := &notesBySHA{
		local:  map[string]string{mergeResultSHA: "note-m"},
		remote: map[string]string{mergeResultSHA: "note-m"},
	}
	h.engine.Notes, h.engine.Republisher = notes, notes
	h.engine.EquivalentProofs = eq
	log := newRecordingLog()
	h.engine.Log = log
	return h, notes, log
}

// The update-branch commit of a pull request whose merge result the
// operator's gate attested: kiln lends M′'s proof and runs no gate.
func TestAMergeResultProofStandsForTheUpdateBranchCommit(t *testing.T) {
	eq := lendable()
	h, _, _ := equivHarness(t, eq)

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.proved != 0 {
		t.Fatalf("the gate ran %d times; the merge result's proof covers this commit", h.proved)
	}
	if !r.Skipped || r.ProvenBy != mergeResultSHA {
		t.Errorf("ledger: skipped=%v proven_by=%q, want the merge result named", r.Skipped, r.ProvenBy)
	}
	if title := lastTitle(h.checks, ports.NameProve); !strings.Contains(title, run.ShortSHA(mergeResultSHA)) {
		t.Errorf("prove check %q does not name the merge result", title)
	}
	// kiln checked the merge itself, against the watched branch.
	if want := sha + " " + mergeResultSHA + " origin main"; !slices.Contains(eq.merges, want) {
		t.Errorf("kiln's own merge check asked %q, want %q", eq.merges, want)
	}
	// Two verifies: the first names the candidate, the second is the one
	// the reuse rests on, as for the tree key.
	if eq.verifies != 2 {
		t.Errorf("warden verified %d times, want 2", eq.verifies)
	}
}

// Every refusal warden names (a drifted dependency, a commit-reading step, a
// replace ref, another merge) runs the gate, and says why in the log and on
// the prove check.
func TestARefusedMergeResultProofRunsTheGateAndSaysWhy(t *testing.T) {
	for _, why := range []string{
		"f00d000: dependencies drifted: package-lock.json",
		"f00d000: commit-scoped steps: version",
		"f00d000: parents differ: f00d000 has [aaaaaaa bbbbbbb], the commit has [aaaaaaa ccccccc]",
		"the base parent ccccccc is not on origin/main's first-parent line",
		"f00d000: not signed by a pinned key (signer SHA256:x)",
		"f00d000: the record's signature does not verify",
		"warden has no merge-result proofs (warden ADR 0012): upgrade warden",
	} {
		t.Run(why, func(t *testing.T) {
			eq := &equivalents{verdict: ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: why}}
			h, _, log := equivHarness(t, eq)

			r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
			h.assertGated(t, r, err)
			lines := log.find("no merge-result proof stands for this commit; proving it")
			if len(lines) != 1 || !strings.Contains(lines[0].kv["why"], why) {
				t.Errorf("the refusal is not logged: %+v", lines)
			}
			if got := provenanceReason(log); !strings.Contains(got, "equivalent key: "+why) {
				t.Errorf("the run's provenance reason does not say why: %q", got)
			}
		})
	}
}

// warden lent a proof, but kiln's own reading of git or the remote says the
// two commits are not the same merge of the watched branch.
func TestKilnsOwnMergeCheckOverridesWarden(t *testing.T) {
	eq := lendable()
	eq.mergeRefusal = "the base parent ccccccc is not an ancestor of origin/main"
	h, _, log := equivHarness(t, eq)

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	h.assertGated(t, r, err)
	if got := provenanceReason(log); !strings.Contains(got, eq.mergeRefusal) {
		t.Errorf("the run's provenance reason does not name kiln's refusal: %q", got)
	}
}

func TestAForkNeverBorrowsAMergeResultProof(t *testing.T) {
	eq := lendable()
	h, _, _ := equivHarness(t, eq)

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, prRef))
	h.assertGated(t, r, err)
	if eq.verifies != 0 {
		t.Errorf("a fork's run asked for an equivalent proof %d times", eq.verifies)
	}
}

func TestTheEquivalentKeyIsOffByDefault(t *testing.T) {
	h := newHarness(t)
	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	h.assertGated(t, r, err)
}

// The exact note comes first: a commit with its own trusted note never asks.
func TestTheCommitsOwnNoteComesBeforeAnEquivalentProof(t *testing.T) {
	eq := lendable()
	h, notes, _ := equivHarness(t, eq)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "own note"}
	notes.local[sha], notes.remote[sha] = "own", "own"

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if err != nil || h.proved != 0 || eq.verifies != 0 || r.ProvenBy != "" {
		t.Errorf("err=%v proved=%d verifies=%d proven_by=%q: the exact note must settle it", err, h.proved, eq.verifies, r.ProvenBy)
	}
}

// A box with both keys asks the tree key first; a tree reuse settles it.
func TestATreeReuseSettlesItBeforeTheEquivalentKey(t *testing.T) {
	eq := lendable()
	h, notes, _ := equivHarness(t, eq)
	h.engine.TreeProofs = reusable()
	notes.local[provenSHA], notes.remote[provenSHA] = "note-p", "note-p"

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil || h.proved != 0 || r.ProvenBy != provenSHA || eq.verifies != 0 {
		t.Errorf("err=%v proved=%d proven_by=%q equivalent verifies=%d: want the tree reuse alone",
			err, h.proved, r.ProvenBy, eq.verifies)
	}
}

// A refused tree key leaves the equivalent key to try, and a gate that runs
// after both still records its tree scope.
func TestARefusedTreeKeyStillTriesTheEquivalentKey(t *testing.T) {
	eq := &equivalents{verdict: ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no proof"}}
	h, _, _ := equivHarness(t, eq)
	h.engine.TreeProofs = &trees{verdict: ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no tree proof"}}

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	h.assertGated(t, r, err)
	if eq.verifies != 1 {
		t.Errorf("the equivalent key was asked %d times, want once", eq.verifies)
	}
	if h.lastProve.TreeRunner != runnerID {
		t.Errorf("the gate lost its tree scope (runner %q)", h.lastProve.TreeRunner)
	}
}

// The lent proof rests on one note object, as every reuse does.
func TestAnEquivalentProofStandsOnOneNoteObject(t *testing.T) {
	t.Run("the remote does not hold it", func(t *testing.T) {
		h, notes, _ := equivHarness(t, lendable())
		delete(notes.remote, mergeResultSHA)
		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
		h.assertGated(t, r, err)
	})
	t.Run("the box holds none", func(t *testing.T) {
		h, notes, _ := equivHarness(t, lendable())
		delete(notes.local, mergeResultSHA)
		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
		h.assertGated(t, r, err)
	})
	t.Run("the remote holds another", func(t *testing.T) {
		h, notes, _ := equivHarness(t, lendable())
		notes.remote[mergeResultSHA] = "note-m-other"
		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
		h.assertGated(t, r, err)
	})
	t.Run("the exact object is tampered or unsigned", func(t *testing.T) {
		h, _, _ := equivHarness(t, lendable())
		v := &exactNotes{trusted: map[string]string{"note-m-signed": mergeResultSHA}}
		h.engine.NoteVerifier = v
		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
		h.assertGated(t, r, err)
		if !slices.Contains(v.asked, mergeResultSHA+" note-m") {
			t.Errorf("verified %q, want M′'s note object note-m", v.asked)
		}
	})
	t.Run("it changes while warden verifies", func(t *testing.T) {
		eq := lendable()
		h, notes, _ := equivHarness(t, eq)
		h.engine.EquivalentProofs = &changingDuring{equivalents: eq, change: func() { notes.local[mergeResultSHA] = "note-m2" }}
		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
		h.assertGated(t, r, err)
	})
}

// changingDuring replaces the box's note inside the second verify, as a
// concurrent notes fetch could.
type changingDuring struct {
	*equivalents
	change func()
}

func (c *changingDuring) Verify(ctx context.Context, dir, sha string, exclude []string, note, remote, branch string) ports.ProvenanceResult {
	v := c.equivalents.Verify(ctx, dir, sha, exclude, note, remote, branch)
	if c.verifies == 2 {
		c.change()
	}
	return v
}

func TestNoEquivalentReuseWhereWardenPostsItsOwnStatus(t *testing.T) {
	h, notes, _ := equivHarness(t, lendable())
	notes.postsStatus = true

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	h.assertGated(t, r, err)
}

// A merge result whose note never reached the remote is excluded, and a
// published one of the same merge stands instead (ADR 0011).
func TestAnUnpublishedMergeResultGivesWayToAPublishedOne(t *testing.T) {
	const second = "d00d0000d00d0000d00d0000d00d0000d00d0000"
	eq := &equivalents{candidates: []candidate{{sha: mergeResultSHA}, {sha: second}}}
	h, notes, _ := equivHarness(t, eq)
	delete(notes.remote, mergeResultSHA)
	notes.local[second], notes.remote[second] = "note-2", "note-2"

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if err != nil || h.proved != 0 || r.ProvenBy != second {
		t.Fatalf("err=%v proved=%d proven_by=%q: want the published merge result", err, h.proved, r.ProvenBy)
	}
	if last := eq.excluded[len(eq.excluded)-1]; !slices.Equal(last, []string{mergeResultSHA}) {
		t.Errorf("last verify excluded %q, want the unpublished candidate", last)
	}
}

// provenanceReason is the reason of the run's one provenance decision, as
// the log gives it.
func provenanceReason(log recordingLog) string {
	lines := log.find("provenance")
	if len(lines) != 1 {
		return ""
	}
	return lines[0].kv["reason"]
}

// kiln's own check refusing a candidate ends the search: every candidate
// shares this commit's tree and parents, so asking warden for the next would
// only be refused again (#255 review).
func TestKilnsOwnMergeCheckEndsTheSearch(t *testing.T) {
	const second = "d00d0000d00d0000d00d0000d00d0000d00d0000"
	eq := &equivalents{
		candidates:   []candidate{{sha: mergeResultSHA}, {sha: second}},
		mergeRefusal: "the base parent ccccccc is not on origin/main's first-parent line",
	}
	h, notes, _ := equivHarness(t, eq)
	notes.local[second], notes.remote[second] = "note-2", "note-2"

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	h.assertGated(t, r, err)
	if len(eq.merges) != 1 || eq.verifies != 2 {
		t.Errorf("merge checks %d, verifies %d: want one candidate judged, then the gate", len(eq.merges), eq.verifies)
	}
}

// #239 for the equivalent key: the verify the loan rests on judges the note
// object the box holds for M′, not whatever the ref names while warden runs.
// The box holds note-m2, whose dependencies drifted; the ref named the
// undrifted note-m only during the verify.
func TestAMergeResultLoanIsJudgedOnTheNoteItLends(t *testing.T) {
	eq := lendable()
	eq.judged = map[string]ports.ProvenanceResult{
		"note-m":  eq.verdict,
		"note-m2": {Decision: ports.DecisionReprove, Reason: "f00d000: dependencies drifted"},
	}
	h, notes, _ := equivHarness(t, eq)
	notes.local[mergeResultSHA], notes.remote[mergeResultSHA] = "note-m2", "note-m2"

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	h.assertGated(t, r, err)
	if !slices.Equal(eq.pins, []string{"", "note-m2"}) {
		t.Errorf("verifies pinned %q, want the second pinned to the box's note-m2", eq.pins)
	}
}
