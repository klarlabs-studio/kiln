package engine

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/gittest"
)

// reattestedNotes stands in for warden verify: a note that says "signed:"
// verifies anywhere; one that says "reattested:" is a re-attestation, which
// verifies only with the watched branch in place.
type reattestedNotes struct {
	box   *gittest.Repo
	bases []ports.NoteBase
	// during runs while a note is verified against the branch.
	during func()
}

func (v *reattestedNotes) judge(note string, base *ports.NoteBase) ports.ProvenanceResult {
	body := v.box.Git("cat-file", "-p", note)
	switch {
	case strings.HasPrefix(body, "signed:"):
		return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	case strings.HasPrefix(body, "unreadable-refused:"):
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "can't be read as a warden run record", Reattested: true}
	case strings.HasPrefix(body, "reattested-unstageable:"):
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "could not stage the note to verify"}
	case strings.HasPrefix(body, "reattested-unreadable:"):
		return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed", Reattested: true}
	case strings.HasPrefix(body, "reattested-other-tree:"):
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "the note is for another tree", Reattested: true}
	case strings.HasPrefix(body, "reattested:") && base != nil:
		return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "re-attested", Reattested: true,
			ReattestedFrom: strings.TrimSpace(strings.TrimPrefix(body, "reattested:"))}
	case strings.HasPrefix(body, "reattested:"):
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no base branch", Reattested: true,
			ReattestedFrom: strings.TrimSpace(strings.TrimPrefix(body, "reattested:"))}
	}
	return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "unsigned note"}
}

// NoteReattested tells a re-attestation by its body; a note the box can't
// read counts as one.
func (v *reattestedNotes) NoteReattested(_ context.Context, _, note string) bool {
	body, err := exec.Command("git", "-C", v.box.Dir, "cat-file", "-p", note).Output()
	return err != nil || strings.HasPrefix(string(body), "reattested")
}

func (v *reattestedNotes) VerifyNote(_ context.Context, _, _, note string, _ isolation.Policy) ports.ProvenanceResult {
	return v.judge(note, nil)
}

func (v *reattestedNotes) VerifyNoteOn(_ context.Context, _, _, note string, _ isolation.Policy, base ports.NoteBase) ports.ProvenanceResult {
	v.bases = append(v.bases, base)
	if v.during != nil {
		v.during()
	}
	return v.judge(note, &base)
}

// reattestedMerge is a merge on main whose remote holds a re-attested note,
// and a box whose full gate passes and writes its own note.
func reattestedMerge(t *testing.T, ref string) (*harness, noteRepos, *reattestedNotes, Request) {
	t.Helper()
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "reattested: "+strings.Repeat("e", 40), repos.sha)
	h := withRealNotes(t, repos)
	verifier := &reattestedNotes{box: repos.box}
	h.engine.NoteVerifier = verifier
	h.engine.Forge = &fakeForge{green: true, tip: repos.sha}
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: the box's gate", repos.sha)
		return ports.ErrGatePassedUnpublished
	})
	r := proveOnly(t, isolation.EventPush, false, ref)
	r.SHA, r.Dir = repos.sha, repos.box.Dir
	// The commit's own plan governs, as accept needs.
	h.engine.CommitPipeline, h.engine.PipelineFrom = &commitPipelines{pipeline: r.Pipeline}, PipelineFromCommit
	return h, repos, verifier, r
}

// Under compare the full gate runs and stands; the remote's re-attested
// note is judged with the watched branch in place and recorded beside the
// box's own note, which stays local. Nothing is pushed.
func TestCompareRecordsTheReattestedNoteBesideTheGate(t *testing.T) {
	h, repos, verifier, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	theirs := repos.remoteNote(t)

	r, err := h.engine.Execute(t.Context(), req)
	if err != nil || r.Phase != run.PhaseSucceeded || h.proved != 1 {
		t.Fatalf("err %v, phase %s, proved %d; want the gate's green", err, r.Phase, h.proved)
	}
	if r.Reattested == nil || !r.Reattested.Accepted || r.Reattested.Note != theirs ||
		r.Reattested.From != strings.Repeat("e", 40) {
		t.Errorf("recorded %+v, want the remote's note %s, accepted", r.Reattested, theirs)
	}
	if r.ProofNote != repos.note(repos.box) || r.ProofNote == theirs {
		t.Errorf("proof note %s, want the box's own", r.ProofNote)
	}
	if got := repos.remoteNote(t); got != theirs {
		t.Errorf("remote note %s, want %s untouched", got, theirs)
	}
	if len(verifier.bases) != 1 || verifier.bases[0].Branch != "main" {
		t.Errorf("judged on %+v, want the watched branch", verifier.bases)
	}
}

// Under off, a re-attested note on the remote is today's conflict.
func TestOffLeavesAReattestedNoteAsToday(t *testing.T) {
	h, _, verifier, req := reattestedMerge(t, "refs/heads/main")
	r, err := h.engine.Execute(t.Context(), req)
	if !errors.Is(err, ports.ErrProvenanceUnpublished) || r.Cause != run.CauseProvenance {
		t.Fatalf("err %v, cause %q; want today's provenance failure", err, r.Cause)
	}
	if r.Reattested != nil || len(verifier.bases) != 0 {
		t.Errorf("recorded %+v, judged on %+v; want nothing", r.Reattested, verifier.bases)
	}
}

// While main is red, its last full run left a red prove check on the
// merge's parent: compare records the refusal; the gate's green stands.
func TestCompareRecordsARedParent(t *testing.T) {
	h, _, _, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	h.engine.Forge.(*fakeForge).green = false
	r, err := h.engine.Execute(t.Context(), req)
	if err != nil {
		t.Fatalf("err %v, want the gate's green", err)
	}
	if r.Reattested == nil || r.Reattested.Accepted || !strings.Contains(r.Reattested.Reason, "parent") {
		t.Errorf("recorded %+v, want refused for the red parent", r.Reattested)
	}
}

// Only a trusted push to the watched branch is compared: another branch
// stays as today.
func TestCompareLeavesOtherRefsAsToday(t *testing.T) {
	h, _, verifier, req := reattestedMerge(t, "refs/heads/feature")
	h.engine.ReattestedCompare = true
	if _, err := h.engine.Execute(t.Context(), req); !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err %v, want today's provenance failure", err)
	}
	if len(verifier.bases) != 0 {
		t.Errorf("judged on %+v, want no base for another ref", verifier.bases)
	}
}

// compare judges the remote's note as it stood before this gate wrote
// anything. One that arrives, or changes, during the gate is recorded as
// such, never judged, and is today's conflict.
func TestCompareJudgesOnlyTheNoteBeforeTheGate(t *testing.T) {
	for name, tc := range map[string]struct {
		before  bool
		want    string
		arrives string
	}{
		"arrives during the gate": {false, "arrived during this gate", ""},
		"changes during the gate": {true, "changed during this gate", ""},
		// An ordinary note is no re-attestation: nothing to record.
		"an ordinary note arrives": {false, "", "signed: someone's gate"},
	} {
		t.Run(name, func(t *testing.T) {
			repos := newNoteRepos(t)
			if tc.before {
				repos.upstream.Git("notes", "--ref=warden", "add", "-m", "reattested: "+strings.Repeat("e", 40), repos.sha)
			}
			h := withRealNotes(t, repos)
			verifier := &reattestedNotes{box: repos.box}
			h.engine.NoteVerifier = verifier
			h.engine.ReattestedCompare = true
			h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
				h.proved++
				arrives := tc.arrives
				if arrives == "" {
					arrives = "reattested: " + strings.Repeat("f", 40)
				}
				repos.upstream.Git("notes", "--ref=warden", "add", "-f", "-m", arrives, repos.sha)
				repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: the box's gate", repos.sha)
				return ports.ErrGatePassedUnpublished
			})
			req := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
			req.SHA, req.Dir = repos.sha, repos.box.Dir
			r, err := h.engine.Execute(t.Context(), req)
			// Never judged, so never verified: today's conflict. An ordinary
			// note is today's case, whatever that decides.
			if tc.want != "" && !errors.Is(err, ports.ErrProvenanceUnpublished) {
				t.Fatalf("err %v, want today's conflict", err)
			}
			if len(verifier.bases) != 0 {
				t.Errorf("judged on %+v, want a note that arrived or changed never judged", verifier.bases)
			}
			if tc.want == "" {
				if r.Reattested != nil {
					t.Errorf("recorded %+v for an ordinary note", r.Reattested)
				}
				return
			}
			if r.Reattested == nil || r.Reattested.Accepted || !strings.Contains(r.Reattested.Reason, tc.want) ||
				r.Reattested.Note != repos.remoteNote(t) {
				t.Errorf("recorded %+v, want %q, not judged", r.Reattested, tc.want)
			}
		})
	}
}

// Under off, a re-attested note never stands in, and the reason says so
// on purpose rather than by a missing ref.
func TestOffRefusesAReattestedNoteWithItsReason(t *testing.T) {
	h, repos, _, req := reattestedMerge(t, "refs/heads/main")
	repos.box.Git("fetch", "-q", "origin", "refs/notes/warden:refs/notes/warden")
	prior := h.engine.readPriorNote(t.Context(), req)
	policy := isolation.For(isolation.EventPush, false)
	v, confirmed := h.engine.confirmSkip(t.Context(), req, policy,
		ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "warden verify passed"}, prior, ports.DiscardLogger())
	if v.Skip() || confirmed || !strings.Contains(v.Reason, "re-attested notes are off on this box") {
		t.Errorf("verdict %+v, confirmed %v; want refused with the setting's reason", v, confirmed)
	}
}

// fakeForge is the forge's word on the watched branch.
type fakeForge struct {
	green  bool
	tip    string
	tipErr error
	// parent is the merge's first parent, as the forge adapter reads it.
	parent string
}

func (f *fakeForge) FirstParent(context.Context, string, string) (string, error) {
	if f.parent == "" {
		return strings.Repeat("a", 40), nil
	}
	return f.parent, nil
}

func (f *fakeForge) GateGreen(context.Context, string, string) (bool, string) {
	if f.green {
		return true, ""
	}
	return false, "the parent's prove check is not green"
}

func (f *fakeForge) BranchTip(context.Context, string) (string, error) { return f.tip, f.tipErr }

// compare keeps the gate's own note only once it verifies: one that
// doesn't is today's refusal.
func TestCompareKeepsOnlyAVerifiedOwnNote(t *testing.T) {
	h, repos, _, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "unsigned: a gate step's own", repos.sha)
		return ports.ErrGatePassedUnpublished
	})
	if _, err := h.engine.Execute(t.Context(), req); !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Errorf("err %v, want the unverified note refused", err)
	}
}

// compare says what it would have done also when the gate fails: the case
// a re-attested note would have hidden.
func TestCompareRecordsAFailedGateToo(t *testing.T) {
	h, _, _, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		return errors.New("warden gate failed: step test failed")
	})
	r, err := h.engine.Execute(t.Context(), req)
	if err == nil {
		t.Fatal("the failed gate passed")
	}
	if r.Reattested == nil || !r.Reattested.Accepted {
		t.Errorf("recorded %+v, want the note judged beside the failed gate", r.Reattested)
	}
}

// compare's record follows accept's rules: with another note on the box,
// accept would gate, and the record says so.
func TestCompareSaysAcceptWouldGateWithAnotherNoteOnTheBox(t *testing.T) {
	h, repos, _, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: an older gate on the box", repos.sha)
	r, err := h.engine.Execute(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r.Reattested == nil || r.Reattested.Accepted || !strings.Contains(r.Reattested.Reason, "another note") {
		t.Errorf("recorded %+v, want it refused for the box's other note", r.Reattested)
	}
}

// A remote re-attested note that doesn't verify is today's conflict, under
// compare too: the gate's own note never stands beside a remote proof
// nobody can check.
func TestAnUnverifiedRemoteNoteIsStillAConflict(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "reattested-other-tree: x", repos.sha)
	h := withRealNotes(t, repos)
	h.engine.NoteVerifier = &reattestedNotes{box: repos.box}
	h.engine.Forge = &fakeForge{green: true, tip: repos.sha}
	h.engine.ReattestedCompare = true
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: the box's gate", repos.sha)
		return ports.ErrGatePassedUnpublished
	})
	req := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
	req.SHA, req.Dir = repos.sha, repos.box.Dir
	if _, err := h.engine.Execute(t.Context(), req); !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Errorf("err %v, want the unverified remote note refused", err)
	}
}

// An operator's retry of a merge whose remote holds a verified re-attested
// note runs its full gate, and its green stands beside the note.
func TestARetryIsComparedAfterItsGate(t *testing.T) {
	h, _, _, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	req.Retry = &run.RetryRequest{ID: "r1", Reason: "the operator asked"}
	r, err := h.engine.Execute(t.Context(), req)
	if err != nil || h.proved != 1 {
		t.Fatalf("err %v, proved %d; want the retry's green", err, h.proved)
	}
	if r.Reattested == nil || r.Reattested.Accepted {
		t.Errorf("recorded %+v, want the note judged and refused for the retry", r.Reattested)
	}
}

// The remote's note must still be the verified one afterwards: replaced
// while it was verified, it is today's conflict.
func TestARemoteNoteReplacedWhileComparedIsAConflict(t *testing.T) {
	h, repos, verifier, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	verifier.during = func() {
		repos.upstream.Git("notes", "--ref=warden", "add", "-f", "-m", "someone else's", repos.sha)
	}
	r, err := h.engine.Execute(t.Context(), req)
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Errorf("err %v, want the replaced note refused", err)
	}
	// The record says what decided, made once: not a second look at a
	// remote that changed again.
	if r.Reattested == nil || !strings.Contains(r.Reattested.Reason, "changed while it was checked") {
		t.Errorf("recorded %+v, want the refusal that decided", r.Reattested)
	}
}

// A re-attested note whose verification fails before warden tells what it
// is stays recorded, refused with the reason.
func TestAReattestedNoteThatCantBeVerifiedIsRecorded(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "reattested-unstageable: x", repos.sha)
	h := withRealNotes(t, repos)
	h.engine.NoteVerifier = &reattestedNotes{box: repos.box}
	h.engine.Forge = &fakeForge{green: true, tip: repos.sha}
	h.engine.ReattestedCompare = true
	req := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
	req.SHA, req.Dir = repos.sha, repos.box.Dir
	r, _ := h.engine.Execute(t.Context(), req)
	if r.Reattested == nil || r.Reattested.Verified || !strings.Contains(r.Reattested.Reason, "could not stage") {
		t.Errorf("recorded %+v, want refused with the reason", r.Reattested)
	}
}

// adoptFails is a remote note that could not be brought in.
type adoptFails struct{}

func (adoptFails) AdoptRemoteNote(context.Context, string, string) (string, error) {
	return "", errors.New("fetch failed")
}

// compare's record on a failed gate checks the remote's note again after
// verifying it, as accept would: replaced meanwhile, it would not stand.
func TestCompareOnAFailedGateRechecksTheRemoteNote(t *testing.T) {
	h, repos, verifier, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		return errors.New("warden gate failed: step test failed")
	})
	verifier.during = func() {
		repos.upstream.Git("notes", "--ref=warden", "add", "-f", "-m", "someone else's", repos.sha)
	}
	r, _ := h.engine.Execute(t.Context(), req)
	if r.Reattested == nil || r.Reattested.Accepted {
		t.Errorf("recorded %+v, want it refused: the note changed while it was checked", r.Reattested)
	}
}

// Verified means verified as accept verifies, against the forge's tip:
// with no tip from the forge, the gate's own note never stands beside the
// remote's.
func TestNoForgeTipMeansNotVerified(t *testing.T) {
	h, _, _, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	h.engine.Forge.(*fakeForge).tipErr = errors.New("no answer")
	if _, err := h.engine.Execute(t.Context(), req); !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Errorf("err %v, want today's conflict", err)
	}
}

// On a failed gate too, an ordinary note that arrived meanwhile is no
// re-attestation: compare records nothing.
func TestAnOrdinaryNoteArrivingOnAFailedGateIsNotRecorded(t *testing.T) {
	repos := newNoteRepos(t)
	h := withRealNotes(t, repos)
	h.engine.NoteVerifier = &reattestedNotes{box: repos.box}
	h.engine.ReattestedCompare = true
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.upstream.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: someone's gate", repos.sha)
		return errors.New("warden gate failed: step test failed")
	})
	req := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
	req.SHA, req.Dir = repos.sha, repos.box.Dir
	r, _ := h.engine.Execute(t.Context(), req)
	if r.Reattested != nil {
		t.Errorf("recorded %+v for an ordinary note", r.Reattested)
	}
}

// A pull request's run under compare is today's conflict too: only a
// trusted push to the watched branch is compared.
func TestCompareLeavesAPullRequestAsToday(t *testing.T) {
	h, _, verifier, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	req.Event, req.Ref = isolation.EventPullRequest, "refs/pull/7/head"
	if _, err := h.engine.Execute(t.Context(), req); !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err %v, want today's provenance failure", err)
	}
	if len(verifier.bases) != 0 {
		t.Errorf("judged on %+v, want a pull request never compared", verifier.bases)
	}
}

// Any other conflict fails under compare as under off: an ordinary remote
// note that doesn't verify is no re-attestation, and the gate's own note
// never ends that conflict.
func TestCompareLeavesAnOrdinaryConflictAsToday(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "unsigned: someone's", repos.sha)
	h := withRealNotes(t, repos)
	h.engine.NoteVerifier = &reattestedNotes{box: repos.box}
	h.engine.Forge = &fakeForge{green: true, tip: repos.sha}
	h.engine.ReattestedCompare = true
	req := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
	req.SHA, req.Dir = repos.sha, repos.box.Dir
	r, err := h.engine.Execute(t.Context(), req)
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err %v, want today's provenance failure", err)
	}
	if r.Reattested != nil {
		t.Errorf("recorded %+v for an ordinary note", r.Reattested)
	}
}

// A re-attested note whose source can't be read is never verified: it
// ends no conflict.
func TestANoteWithAnUnreadableSourceIsNeverVerified(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "reattested-unreadable: x", repos.sha)
	h := withRealNotes(t, repos)
	h.engine.NoteVerifier = &reattestedNotes{box: repos.box}
	h.engine.Forge = &fakeForge{green: true, tip: repos.sha}
	h.engine.ReattestedCompare = true
	req := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
	req.SHA, req.Dir = repos.sha, repos.box.Dir
	h.engine.CommitPipeline, h.engine.PipelineFrom = &commitPipelines{pipeline: req.Pipeline}, PipelineFromCommit
	r, err := h.engine.Execute(t.Context(), req)
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Errorf("err %v, want today's conflict", err)
	}
	if r.Reattested == nil || r.Reattested.Verified {
		t.Errorf("recorded %+v, want not verified", r.Reattested)
	}
}

// A note the verifier refused keeps its own reason: the re-attestation
// policy speaks only for a note that verified.
func TestARefusedNoteKeepsItsOwnReason(t *testing.T) {
	h, repos, _, req := reattestedMerge(t, "refs/heads/main")
	repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "unreadable-refused: x", repos.sha)
	prior := h.engine.readPriorNote(t.Context(), req)
	policy := isolation.For(isolation.EventPush, false)
	v, _ := h.engine.confirmSkip(t.Context(), req, policy,
		ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "warden verify passed"}, prior, ports.DiscardLogger())
	if v.Skip() || !strings.Contains(v.Reason, "can't be read as a warden run record") {
		t.Errorf("verdict %+v, want the verifier's own reason", v)
	}
}

// When warden's own push replaces the remote's re-attested note with the
// gate's full note, compare still records its judgment of the note as it
// was on the remote before the gate: the full note may take its place.
func TestCompareRecordsTheNoteWardenReplaced(t *testing.T) {
	h, repos, verifier, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	before := repos.remoteNote(t)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("fetch", "-q", "origin", "refs/notes/warden:refs/notes/warden")
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: the box's gate", repos.sha)
		repos.box.Git("push", "-q", "origin", "refs/notes/warden")
		return nil
	})
	r, err := h.engine.Execute(t.Context(), req)
	if err != nil || h.proved != 1 {
		t.Fatalf("err %v, proved %d; want the gate's green", err, h.proved)
	}
	if after := repos.remoteNote(t); after == before {
		t.Fatalf("the remote still holds %s: the stand-in push did not replace it", before)
	}
	if r.Reattested == nil || r.Reattested.Note != before || !r.Reattested.Verified {
		t.Errorf("recorded %+v, want the note the remote held before the gate, judged", r.Reattested)
	}
	if len(verifier.bases) != 1 {
		t.Errorf("judged %d times, want once", len(verifier.bases))
	}
}

// A change on the remote that this run's gate didn't make is never taken
// for its replacement, whatever the box's note ref says: it stays
// recorded as changed, not judged.
func TestAnotherPublishersReplacementIsNotTheGates(t *testing.T) {
	h, repos, verifier, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.upstream.Git("notes", "--ref=warden", "add", "-f", "-m", "reattested: "+strings.Repeat("f", 40), repos.sha)
		repos.box.Git("fetch", "-q", "origin", "+refs/notes/warden:refs/notes/warden")
		return errors.New("warden gate failed: step test failed")
	})
	r, _ := h.engine.Execute(t.Context(), req)
	if len(verifier.bases) != 0 {
		t.Errorf("judged on %+v, want nothing judged", verifier.bases)
	}
	if r.Reattested == nil || !strings.Contains(r.Reattested.Reason, "changed during this gate") {
		t.Errorf("recorded %+v, want changed during this gate, not judged", r.Reattested)
	}
}

// Another publisher's full note that replaced the re-attestation during
// the gate, and stands as the proof, is not this gate's replacement: the
// record says the remote's note changed, not judged.
func TestAnotherPublishersFullNoteIsNotTheGates(t *testing.T) {
	h, repos, verifier, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.upstream.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: someone else's full note", repos.sha)
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: the box's gate", repos.sha)
		return ports.ErrGatePassedUnpublished
	})
	r, _ := h.engine.Execute(t.Context(), req)
	if len(verifier.bases) != 0 {
		t.Errorf("judged on %+v, want nothing judged", verifier.bases)
	}
	if r.Reattested == nil || !strings.Contains(r.Reattested.Reason, "changed during this gate") {
		t.Errorf("recorded %+v, want changed during this gate, not judged", r.Reattested)
	}
}

// A re-attested note the remote held before the gate and that is gone
// after it is recorded as such, not judged.
func TestARemovedReattestedNoteIsRecorded(t *testing.T) {
	h, repos, verifier, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	before := repos.remoteNote(t)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.upstream.Git("notes", "--ref=warden", "remove", repos.sha)
		return errors.New("warden gate failed: step test failed")
	})
	r, _ := h.engine.Execute(t.Context(), req)
	if len(verifier.bases) != 0 {
		t.Errorf("judged on %+v, want nothing judged", verifier.bases)
	}
	if r.Reattested == nil || r.Reattested.Note != before || !strings.Contains(r.Reattested.Reason, "gone") {
		t.Errorf("recorded %+v, want the gone note recorded", r.Reattested)
	}
}

// A remote that can't be read after the gate, when it held a re-attested
// note before, is recorded as such, not judged.
func TestAnUnreadableRemoteAfterTheGateIsRecorded(t *testing.T) {
	h, repos, verifier, req := reattestedMerge(t, "refs/heads/main")
	h.engine.ReattestedCompare = true
	before := repos.remoteNote(t)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))
		return errors.New("warden gate failed: step test failed")
	})
	r, _ := h.engine.Execute(t.Context(), req)
	if len(verifier.bases) != 0 {
		t.Errorf("judged on %+v, want nothing judged", verifier.bases)
	}
	if r.Reattested == nil || r.Reattested.Note != before || !strings.Contains(r.Reattested.Reason, "could not be read after this gate") {
		t.Errorf("recorded %+v, want the unreadable remote recorded", r.Reattested)
	}
}
