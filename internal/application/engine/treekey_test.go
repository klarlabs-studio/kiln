package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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
	// watched is the remote and branch of every verify (#269).
	watched []string
	// since is the last tip seen on the ref, as each verify was given it (#276).
	since []string
	// excluded is the exclusion list of every verify, in order.
	excluded [][]string
	// candidates, when set, are the tree-identical proofs warden considers,
	// in notes order; it lends the first that is neither excluded nor
	// refused, as warden verify --exclude does (kiln#216). verdict is then
	// unused.
	candidates []candidate
	// noExclude is a warden without --exclude (before kiln#216).
	noExclude bool
	// ignoreExclude is a warden that takes --exclude and disregards it.
	ignoreExclude bool
	// during runs inside the given verify (1-based), as warden reads notes.
	during func(verify int)
	// pins is the note object each verify pinned, in order: "" for none.
	pins []string
	// judged, when set, is warden's verdict on a pinned note object: what
	// warden verify --note-object answers (#239). Unset, a pinned verify
	// gives the unpinned verdict and names the pinned object, as a warden
	// that accepts it does.
	judged map[string]ports.ProvenanceResult
	// names, when set, is the object a pinned verdict names, given the
	// pinned one; unset, it names the pinned object.
	names func(pinned string) string
	// treeRefusal is kiln's own tree check's answer; sameTrees records
	// what it was asked, "sha proven".
	treeRefusal string
	sameTrees   []string
}

func (f *trees) SameTree(_ context.Context, _, sha, proven string) string {
	f.sameTrees = append(f.sameTrees, sha+" "+proven)
	return f.treeRefusal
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

func (f *trees) Verify(_ context.Context, _, _, runner string, exclude []string, note, remote, branch, since string) ports.ProvenanceResult {
	f.verifiedRunner = runner
	f.since = append(f.since, since)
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
		if f.names != nil {
			v.ProvenNote = f.names(note)
		}
	}
	return v
}

// verify is warden's unpinned verdict: the first candidate that qualifies.
func (f *trees) verify(exclude []string) ports.ProvenanceResult {
	f.verifies++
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
	if f.ignoreExclude {
		exclude = nil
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
	// publishedErr is a remote that could not be asked.
	publishedErr error
}

func (n *notesBySHA) Published(_ context.Context, _, _, sha string) (bool, error) {
	if n.noRemote {
		return false, ports.ErrNoRemote
	}
	if n.publishedErr != nil {
		return false, n.publishedErr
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
	why := treeVerdict(t, h, tp).Reason

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if got := tp.excluded[len(tp.excluded)-1]; !slices.Equal(got, []string{firstSHA}) {
		t.Errorf("the last verify excluded %v; want the unpublished candidate, leaving warden the published one to refuse", got)
	}
	// warden's refusal on the later ask is the answer: the search ends there,
	// and the reason carries it.
	if tp.verifies != 3 {
		t.Errorf("verified %d times; warden's refusal ends the search", tp.verifies)
	}
	if !strings.Contains(why, "fingerprint differs: runner") {
		t.Errorf("reason %q does not carry warden's refusal", why)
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
// the claim. The exact key only warns on a local checkout; this refuses, and
// does not try another candidate, which could not be published either.
func TestNoTreeReuseWithoutARemote(t *testing.T) {
	h, notes, tp := twoCandidates(t, "")
	notes.noRemote = true

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if tp.verifies != 2 {
		t.Errorf("verified %d times; with no remote the first candidate ends the search", tp.verifies)
	}
}

// A remote that could not be asked says nothing about the candidate: the
// search ends and the gate runs.
func TestARemoteThatCannotBeAskedEndsTheSearch(t *testing.T) {
	h, notes, tp := twoCandidates(t, "")
	notes.publishedErr = errors.New("ls-remote: connection reset")

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if tp.verifies != 2 {
		t.Errorf("verified %d times; a failed ask ends the search", tp.verifies)
	}
}

// A warden that takes --exclude and lends the excluded commit anyway is not
// believed: the gate runs at once.
func TestAWardenThatLendsAnExcludedCommitRunsTheGate(t *testing.T) {
	h, notes, tp := twoCandidates(t, "")
	tp.ignoreExclude = true
	notes.remote[secondSHA] = "note-2"
	why := treeVerdict(t, h, tp).Reason

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if tp.verifies != 3 {
		t.Errorf("verified %d times; the answer that lent an excluded commit ends the search", tp.verifies)
	}
	if !strings.Contains(why, "although it was excluded") {
		t.Errorf("reason %q does not say warden lent an excluded commit", why)
	}
}

// A tree proven many times without publishing gets one gate run, not a
// search through every proof of it.
func TestTheSearchIsBounded(t *testing.T) {
	tp := &trees{}
	for i := range 12 {
		tp.candidates = append(tp.candidates, candidate{sha: strings.Repeat(string(rune('a'+i)), 40)})
	}
	h, notes := treeHarness(t, tp)
	notes.local, notes.remote = map[string]string{}, map[string]string{}
	for _, c := range tp.candidates {
		notes.local[c.sha] = "note-" + c.sha[:1]
	}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	// The first ask, then per candidate its second verify and, but for the
	// last, the ask that excludes it.
	if want := 2 * maxTreeCandidates; tp.verifies != want {
		t.Errorf("verified %d times, want %d: %d candidates at most", tp.verifies, want, maxTreeCandidates)
	}
}

// laterCandidate is a box where the first candidate is unpublished and the
// second and third are published: the second stands unless something
// happens to it while it is bound, in round two (verifies 3 and 4).
func laterCandidate(t *testing.T) (*harness, *notesBySHA, *trees) {
	t.Helper()
	const third = "7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a"
	tp := &trees{candidates: []candidate{{sha: firstSHA}, {sha: secondSHA}, {sha: third}}}
	h, notes := treeHarness(t, tp)
	notes.local = map[string]string{firstSHA: "note-1", secondSHA: "note-2", third: "note-3"}
	notes.remote = map[string]string{secondSHA: "note-2", third: "note-3"}
	return h, notes, tp
}

func TestALaterCandidateWhoseVerifiesDisagreeRunsTheGate(t *testing.T) {
	h, _, tp := laterCandidate(t)
	tp.during = func(verify int) {
		if verify == 4 { // the second verify of the second candidate
			tp.candidates[1].refused = "notes changed"
		}
	}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if tp.verifies != 4 {
		t.Errorf("verified %d times; a disagreeing pair ends the search", tp.verifies)
	}
}

func TestALaterCandidateWhoseNoteChangesRunsTheGate(t *testing.T) {
	h, notes, tp := laterCandidate(t)
	tp.during = func(verify int) {
		if verify == 4 {
			notes.local[secondSHA] = "note-2-replaced"
		}
	}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if tp.verifies != 4 {
		t.Errorf("verified %d times; a changed note ends the search", tp.verifies)
	}
}

// The tree key's reason is bounded, however many candidates it tried.
func TestTheTreeReasonIsBounded(t *testing.T) {
	long := strings.Repeat("fingerprint differs: tools ", 2000)
	got := withKeyReason(ports.ProvenanceResult{Reason: "no note"}, "tree key", long)
	if len(got.Reason) > len("no note; tree key: ")+maxTreeReason {
		t.Errorf("reason is %d bytes", len(got.Reason))
	}
	if !strings.HasSuffix(got.Reason, "…") {
		t.Error("a cut reason does not say it was cut")
	}
}

// treeVerdict asks the tree key alone, before Execute, and returns its
// verdict: the reason a run logs and puts in its summary. The tree key is
// read-only; tp's counters are reset so Execute's own count from zero.
func treeVerdict(t *testing.T, h *harness, tp *trees) ports.ProvenanceResult {
	t.Helper()
	req := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
	exact := ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no note"}
	v, _ := h.engine.treeKey(t.Context(), req, isolation.For(req.Event, req.Fork), exact, ports.DiscardLogger())
	if v.Skip() {
		t.Fatalf("the tree key lent a proof: %+v", v)
	}
	tp.verifies, tp.excluded = 0, nil
	return v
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

// exactNotes is a NoteVerifier that trusts only the note objects it names,
// each for one commit, and records what it was asked.
type exactNotes struct {
	trusted map[string]string // note object → the commit it is trusted for
	asked   []string          // "sha note"
}

func (v *exactNotes) VerifyNote(_ context.Context, _, sha, note string, _ isolation.Policy) ports.ProvenanceResult {
	v.asked = append(v.asked, sha+" "+note)
	if v.trusted[note] == sha {
		return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	}
	return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "not signed by a trusted key"}
}

// #213: a reuse rests on the proven commit's note object the box held before
// warden's verify, still held after, and held by the remote. warden's tree
// verify reads the box's notes ref, which can name another object while it
// runs (#199, #210), so "held before and after" never said that object was
// the one warden accepted. The object the reuse stands on is verified
// itself: here it does not verify, whatever warden said of the ref.
func TestATreeReuseVerifiesTheExactNoteItStandsOn(t *testing.T) {
	h, _ := treeHarness(t, reusable())
	v := &exactNotes{trusted: map[string]string{"note-p-signed": provenSHA}}
	h.engine.NoteVerifier = v

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if !slices.Contains(v.asked, provenSHA+" note-p") {
		t.Errorf("verified %q, want the proven commit's note object note-p", v.asked)
	}
}

// #239: warden's tree-scope checks (tree, fingerprint, runner, commit-scoped
// steps) must judge the note object the reuse rests on. Two notes for P are
// signed by a pinned key, for P, full scope: A, whose fingerprint matches
// this box, and B, an older one whose does not. The box's ref names B before
// and after warden verifies, and A only while it does. Unpinned, warden
// accepts A, kiln lends B, and B's tree scope was never judged. Pinned,
// warden judges B itself and refuses it.
func TestATreeReuseIsJudgedOnTheNoteItLends(t *testing.T) {
	tp := reusable()
	tp.judged = map[string]ports.ProvenanceResult{
		"note-a": tp.verdict,
		"note-b": {Decision: ports.DecisionReprove, Reason: "beef000: fingerprint differs: tools"},
	}
	h, notes := treeHarness(t, tp)
	notes.local[provenSHA], notes.remote[provenSHA] = "note-b", "note-b"
	h.engine.NoteVerifier = &exactNotes{trusted: map[string]string{"note-a": provenSHA, "note-b": provenSHA}}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if !slices.Contains(tp.pins, "note-b") {
		t.Errorf("verifies pinned %q, want the note the box holds, note-b", tp.pins)
	}
}

// The verify the reuse rests on is pinned to the note object the box held
// before it, and warden must name that object back.
func TestATreeReusePinsTheNoteItRestsOn(t *testing.T) {
	tp := reusable()
	h, _ := treeHarness(t, tp)
	h.engine.NoteVerifier = &exactNotes{trusted: map[string]string{"note-p": provenSHA}}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil || h.proved != 0 || r.ProvenBy != provenSHA {
		t.Fatalf("err=%v proved=%d proven_by=%q: want the reuse", err, h.proved, r.ProvenBy)
	}
	if !slices.Equal(tp.pins, []string{"", "note-p"}) {
		t.Errorf("verifies pinned %q, want the first unpinned and the second pinned to note-p", tp.pins)
	}
}

// A pinned verdict that names another object, or none, lends nothing: the
// reuse rests only on the object warden judged.
func TestATreeReuseRefusesAVerdictOnAnotherNote(t *testing.T) {
	for name, named := range map[string]string{
		"another object": "note-q",
		// A warden that took the pin and named nothing back.
		"no object": "",
	} {
		t.Run(name, func(t *testing.T) {
			tp := reusable()
			tp.names = func(string) string { return named }
			h, _ := treeHarness(t, tp)
			h.engine.NoteVerifier = &exactNotes{trusted: map[string]string{"note-p": provenSHA}}

			r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
			h.assertGated(t, r, err)
		})
	}
}

// The same reuse stands when the object it rests on verifies.
func TestATreeReuseStandsOnAnExactNoteThatVerifies(t *testing.T) {
	h, _ := treeHarness(t, reusable())
	h.engine.NoteVerifier = &exactNotes{trusted: map[string]string{"note-p": provenSHA}}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil || h.proved != 0 || r.ProvenBy != provenSHA {
		t.Errorf("err=%v proved=%d proven_by=%q: want the reuse", err, h.proved, r.ProvenBy)
	}
}

// #241: warden compares trees as the clone shows them, and an untrusted run
// can substitute this commit's object with one naming the proven commit's
// tree. kiln's own check, on verified objects, decides too: its refusal
// gates, whatever warden lent.
func TestATreeReuseNeedsKilnsOwnTreeCheck(t *testing.T) {
	tp := reusable()
	tp.treeRefusal = "abc1234's commit object does not hash to its id"
	h, _ := treeHarness(t, tp)
	h.engine.NoteVerifier = &exactNotes{trusted: map[string]string{"note-p": provenSHA}}

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if !slices.Contains(tp.sameTrees, sha+" "+provenSHA) {
		t.Errorf("kiln's tree check asked %q, want this commit against the proven one", tp.sameTrees)
	}
}

// Both keys verify against the watched branch on the pinned remote, as the
// pipeline names it (origin and main by default): its tip there is the
// trusted anchor warden judges reuse against (#269, warden#460), never the
// clone's refs.
func TestTheProofKeysVerifyAgainstTheWatchedBranch(t *testing.T) {
	for name, c := range map[string]struct {
		remote, ref, want string
	}{
		"default":  {"", "", "origin main"},
		"declared": {"upstream", "trunk", "upstream trunk"},
	} {
		t.Run(name, func(t *testing.T) {
			tp := reusable()
			h, _ := treeHarness(t, tp)
			eq := lendable()
			h.engine.EquivalentProofs = eq
			tp.verdict = ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no tree proof"}
			r := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
			r.Pipeline.Watch.Remote, r.Pipeline.Watch.Ref = c.remote, c.ref
			// Whether a proof is lent here does not matter: what each key was
			// asked to verify against does.
			_, _ = h.engine.Execute(t.Context(), r)
			if len(tp.watched) == 0 || tp.watched[0] != c.want {
				t.Errorf("the tree key verified against %q, want %q", tp.watched, c.want)
			}
			if len(eq.watched) == 0 || eq.watched[0] != c.want {
				t.Errorf("the equivalent key verified against %q, want %q", eq.watched, c.want)
			}
		})
	}
}

// pushes is the forge's record of pushes: after -> before, or an error.
type pushes struct {
	before map[string]string
	// stray is returned with ok false, for an adapter that leaves a value.
	stray string
	err   error
	asked []string
}

func (p *pushes) PushBefore(_ context.Context, ref, after string) (string, bool, error) {
	p.asked = append(p.asked, ref+" "+after)
	if p.err != nil {
		return "", false, p.err
	}
	b, ok := p.before[after]
	if !ok {
		return p.stray, false, nil
	}
	return b, ok, nil
}

// The tree key measures the push from what the forge recorded the push
// measured from (#279): its before, which no run on the box can write. The
// run ledger in the clone is not read for it. Without the forge's answer the
// push base comes from history alone (provenance.pushBaseOf).
func TestTheTreeKeyIsGivenTheForgesBeforeOfThePush(t *testing.T) {
	const before = "1111111111111111111111111111111111111111"
	for name, c := range map[string]struct {
		pushes *pushes
		want   string
	}{
		"the forge's before": {&pushes{before: map[string]string{sha: before}}, before},
		"no record of it":    {&pushes{before: map[string]string{}}, ""},
		// ok is the answer, whatever else came back.
		"a value without ok": {&pushes{before: map[string]string{}, stray: before}, ""},
		"the forge errs":     {&pushes{err: errors.New("503")}, ""},
		"no forge to ask":    {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			tp := reusable()
			h, _ := treeHarness(t, tp)
			if c.pushes != nil {
				h.engine.Pushes = c.pushes
			}
			// A ledger naming another tip on the ref is not a source (#279).
			ledgered := &run.Run{ID: "x", SHA: "2222222222222222222222222222222222222222", Ref: "refs/heads/main",
				StartedAt: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
			if err := h.store.Save(ledgered); err != nil {
				t.Fatal(err)
			}
			_, _ = h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
			if len(tp.since) == 0 || tp.since[0] != c.want {
				t.Errorf("the tree key was given %q as the push's before, want %.7q", tp.since, c.want)
			}
			if c.pushes != nil && (len(c.pushes.asked) == 0 || c.pushes.asked[0] != "refs/heads/main "+sha) {
				t.Errorf("the forge was asked %q, want this ref and commit", c.pushes.asked)
			}
		})
	}
}
