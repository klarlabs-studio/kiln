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
)

// acceptBox is a merge whose remote holds a re-attested note (body), on a
// box under KILN_REATTESTED=accept whose gate, when it runs, passes.
func acceptBox(t *testing.T, body string, event isolation.Event, fork bool, ref string) (*harness, noteRepos, Request) {
	t.Helper()
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", body, repos.sha)
	h := withRealNotes(t, repos)
	h.engine.NoteVerifier = &reattestedNotes{box: repos.box}
	h.engine.ReattestedCompare, h.engine.ReattestedAccept = true, true
	h.engine.Forge = &fakeForge{green: true, tip: repos.sha}
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: the box's gate", repos.sha)
		return ports.ErrGatePassedUnpublished
	})
	r := req(t, event, fork, ref)
	prove := []config.Step{config.StepProve}
	r.Pipeline.On = config.On{PullRequest: prove, Push: prove, Tag: prove}
	r.SHA, r.Dir = repos.sha, repos.box.Dir
	// The commit's own plan governs, as accept needs.
	h.engine.CommitPipeline, h.engine.PipelineFrom = &commitPipelines{pipeline: r.Pipeline}, PipelineFromCommit
	return h, repos, r
}

const goodReattest = "reattested: eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

// Under accept, a trusted push to the watched branch whose remote holds a
// re-attested note that verifies, with the branch green, needs no gate:
// the note stands in, recorded as the run's proof.
func TestAcceptLetsAVerifiedReattestedNoteStandIn(t *testing.T) {
	h, repos, req := acceptBox(t, goodReattest, isolation.EventPush, false, "refs/heads/main")
	theirs := repos.remoteNote(t)
	r, err := h.engine.Execute(t.Context(), req)
	if err != nil || h.proved != 0 || !r.Skipped || r.ProofNote != theirs {
		t.Fatalf("err %v, proved %d, skipped %v, proof %s; want the note %s to stand in", err, h.proved, r.Skipped, r.ProofNote, theirs)
	}
	if r.Reattested == nil || !r.Reattested.Accepted {
		t.Errorf("recorded %+v, want it accepted", r.Reattested)
	}
	if got := repos.remoteNote(t); got != theirs {
		t.Errorf("remote note %s, want %s untouched", got, theirs)
	}
}

// Every doubt means the full gate.
func TestAcceptRunsTheFullGateOnAnyDoubt(t *testing.T) {
	for name, tc := range map[string]struct {
		body  string
		event isolation.Event
		fork  bool
		ref   string
		setup func(*testing.T, *harness, noteRepos)
	}{
		"the box's own note changes while the note is checked": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(_ *testing.T, h *harness, repos noteRepos) {
				h.engine.NoteVerifier.(*reattestedNotes).during = func() {
					repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: written meanwhile", repos.sha)
				}
			}},
		"a note for another tree": {"reattested-other-tree: x", isolation.EventPush, false, "refs/heads/main", nil},
		"two notes": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(_ *testing.T, _ *harness, repos noteRepos) {
				repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: an older gate on the box", repos.sha)
			}},
		"a pull request": {goodReattest, isolation.EventPullRequest, false, "refs/pull/7/head", nil},
		"a fork's push":  {goodReattest, isolation.EventPush, true, "refs/heads/main", nil},
		"a tag":          {goodReattest, isolation.EventTag, false, "refs/tags/v1.0.0", nil},
		"another branch": {goodReattest, isolation.EventPush, false, "refs/heads/feature", nil},
		"a retry":        {goodReattest, isolation.EventPush, false, "refs/heads/main", nil},
		"the parent is not green": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(_ *testing.T, h *harness, _ noteRepos) { h.engine.Forge.(*fakeForge).green = false }},
		"no forge to ask": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(_ *testing.T, h *harness, _ noteRepos) { h.engine.Forge = nil }},
		"the forge gives an empty tip": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(_ *testing.T, h *harness, _ noteRepos) { h.engine.Forge.(*fakeForge).tip = "" }},
		"the remote's note could not be brought in": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(_ *testing.T, h *harness, _ noteRepos) { h.engine.Adopter = adoptFails{} }},
		"the commit's full gate failed before": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(t *testing.T, h *harness, repos noteRepos) {
				r := run.New(repos.sha, "refs/heads/main", "push", false, "o/r")
				r.Fail(errors.New("warden gate failed: step test failed"))
				r.Cause = run.CauseCommit
				if err := h.store.Save(r); err != nil {
					t.Fatal(err)
				}
			}},
		"the parent's last run on the branch failed": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(t *testing.T, h *harness, _ noteRepos) {
				parent := strings.Repeat("c", 40)
				h.engine.Forge.(*fakeForge).parent = parent
				green := run.New(parent, "refs/heads/main", "push", false, "o/r")
				green.Succeed()
				red := run.New(parent, "refs/heads/main", "push", false, "o/r")
				red.Fail(errors.New("warden gate failed: step test failed"))
				red.Cause = run.CauseCommit
				for _, r := range []*run.Run{green, red} {
					if err := h.store.Save(r); err != nil {
						t.Fatal(err)
					}
				}
			}},
		"the checkout's plan governs": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(_ *testing.T, h *harness, _ noteRepos) {
				h.engine.CommitPipeline, h.engine.PipelineFrom = nil, PipelineFromWatchedRef
			}},
		"warden posts its own status": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(_ *testing.T, h *harness, _ noteRepos) {
				h.engine.Republisher = postsStatus{NoteRepublisher: h.engine.Republisher}
			}},
		"the forge gives no tip": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(_ *testing.T, h *harness, _ noteRepos) {
				h.engine.Forge.(*fakeForge).tipErr = errors.New("no answer")
			}},
		"an unreadable re-attestation": {"reattested-unreadable: x", isolation.EventPush, false, "refs/heads/main", nil},
		"the plan publishes from main": {goodReattest, isolation.EventPush, false, "refs/heads/main", nil},
		"the commit last failed to publish": {goodReattest, isolation.EventPush, false, "refs/heads/main",
			func(t *testing.T, h *harness, repos noteRepos) {
				r := run.New(repos.sha, "refs/heads/main", "push", false, "o/r")
				r.Fail(errors.New("the note did not reach origin"))
				r.Cause = run.CauseProvenance
				if err := h.store.Save(r); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			h, repos, req := acceptBox(t, tc.body, tc.event, tc.fork, tc.ref)
			if tc.setup != nil {
				tc.setup(t, h, repos)
			}
			switch name {
			case "a retry":
				req.Retry = &run.RetryRequest{ID: "r1", Reason: "the operator asked"}
			case "the plan publishes from main":
				// The commit's own plan, which governs, publishes.
				req.Pipeline.On.Push = []config.Step{config.StepProve, config.StepPublish}
				h.engine.CommitPipeline = &commitPipelines{pipeline: req.Pipeline}
			}
			r, err := h.engine.Execute(t.Context(), req)
			if r != nil && r.Skipped {
				t.Fatalf("the note stood in: %+v", r.Reattested)
			}
			// A fork's push and a tag this box can't release are refused
			// before any gate; every other case runs it in full.
			refusedEarlier := tc.fork || tc.event == isolation.EventTag
			if refusedEarlier && (err == nil || h.proved != 0) {
				t.Errorf("err %v, proved %d; want refused before the gate", err, h.proved)
			}
			if !refusedEarlier && h.proved != 1 {
				t.Errorf("proved %d (err %v); want the full gate", h.proved, err)
			}
		})
	}
}

// A note that verifies under compare is recorded, never stood in.
func TestCompareNeverLetsANoteStandIn(t *testing.T) {
	h, _, req := acceptBox(t, goodReattest, isolation.EventPush, false, "refs/heads/main")
	h.engine.ReattestedAccept = false
	if _, err := h.engine.Execute(t.Context(), req); err != nil || h.proved != 1 {
		t.Errorf("err %v, proved %d; want the full gate", err, h.proved)
	}
}

// A plan that names its watched branch in full is judged against the
// branch by its name, and gates in full: which plan governs such a branch
// is not what accept may decide on.
func TestAcceptGatesAFullyNamedWatchedBranch(t *testing.T) {
	h, _, req := acceptBox(t, goodReattest, isolation.EventPush, false, "refs/heads/main")
	req.Pipeline.Watch.Ref = "refs/heads/main"
	verifier := h.engine.NoteVerifier.(*reattestedNotes)
	if _, err := h.engine.Execute(t.Context(), req); err != nil || h.proved != 1 {
		t.Fatalf("err %v, proved %d; want the full gate", err, h.proved)
	}
	if len(verifier.bases) == 0 || verifier.bases[0].Branch != "main" {
		t.Errorf("judged on %+v, want the branch main", verifier.bases)
	}
}

// postsStatus is a remote whose commit warden posts its own status for.
type postsStatus struct{ ports.NoteRepublisher }

func (postsStatus) WardenPostsStatus(context.Context, string, string) (bool, error) { return true, nil }

// When accept refused, its refusal is the record: the comparison isn't
// asked a second time, and says nothing else.
func TestAcceptsRefusalIsTheRecord(t *testing.T) {
	h, repos, req := acceptBox(t, goodReattest, isolation.EventPush, false, "refs/heads/main")
	verifier := h.engine.NoteVerifier.(*reattestedNotes)
	once := false
	verifier.during = func() {
		if !once {
			once = true
			repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: written meanwhile", repos.sha)
		}
	}
	r, _ := h.engine.Execute(t.Context(), req)
	if h.proved != 1 {
		t.Fatalf("proved %d, want the full gate", h.proved)
	}
	if r.Reattested == nil || r.Reattested.Accepted || !strings.Contains(r.Reattested.Reason, "own note") {
		t.Errorf("recorded %+v, want accept's refusal", r.Reattested)
	}
	if len(verifier.bases) != 1 {
		t.Errorf("judged %d times, want once", len(verifier.bases))
	}
}

// Accept's refusal, reused as the record after the gate, ends no conflict
// unless the remote still holds the note it verified: replaced during the
// gate, it is today's conflict.
func TestAcceptsRefusalEndsNoConflictOnceTheRemoteChanged(t *testing.T) {
	h, repos, req := acceptBox(t, goodReattest, isolation.EventPush, false, "refs/heads/main")
	h.engine.Forge.(*fakeForge).green = false // refused: the parent is red
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.upstream.Git("notes", "--ref=warden", "add", "-f", "-m", "someone else's", repos.sha)
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: the box's gate", repos.sha)
		return ports.ErrGatePassedUnpublished
	})
	if _, err := h.engine.Execute(t.Context(), req); !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Errorf("err %v, want today's conflict", err)
	}
}

// An ordinary note on the remote is no re-attestation: accept records
// nothing for it, as compare doesn't.
func TestAcceptRecordsNothingForAnOrdinaryNote(t *testing.T) {
	h, _, req := acceptBox(t, "unsigned: someone's", isolation.EventPush, false, "refs/heads/main")
	r, _ := h.engine.Execute(t.Context(), req)
	if r != nil && r.Reattested != nil {
		t.Errorf("recorded %+v for an ordinary note", r.Reattested)
	}
}
