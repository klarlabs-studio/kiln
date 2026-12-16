package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// The note kiln trusts or publishes must be the one this box verified, or the
// one this run's gate wrote (#199, #206). These run against real git: an
// upstream repository and the box's clone of it, with kiln's real notes
// adapter between them. warden is stood in for by what it leaves behind: a
// note in the box's refs/notes/warden.

type noteRepos struct {
	upstream, box *gittest.Repo
	sha           string
}

func newNoteRepos(t *testing.T) noteRepos {
	t.Helper()
	upstream := gittest.New(t)
	commit := upstream.Commit("first", "app.txt", "one\n")
	return noteRepos{upstream: upstream, box: upstream.Clone(t), sha: commit}
}

// note is the object id of repo's warden note for the commit, "" for none.
func (n noteRepos) note(repo *gittest.Repo) string {
	return repo.Git("notes", "--ref=warden", "list", n.sha)
}

func (n noteRepos) remoteNote(t *testing.T) string {
	t.Helper()
	out := n.upstream.Git("for-each-ref", "refs/notes/warden")
	if out == "" {
		return ""
	}
	return n.note(n.upstream)
}

func (n noteRepos) request(t *testing.T) Request {
	t.Helper()
	r := req(t, isolation.EventPullRequest, false, "refs/pull/199/head")
	r.SHA, r.Dir = n.sha, n.box.Dir
	return r
}

func withRealNotes(t *testing.T, repos noteRepos) *harness {
	t.Helper()
	h := newHarness(t)
	notes := provenance.NewNotes(execx.NewSystem())
	h.engine.Notes, h.engine.Republisher = notes, notes
	h.engine.NoteVerifier = signedNotes(repos.box)
	return h
}

// signedNotes stands in for warden verify of one note object: it reads that
// exact object from the box and trusts it when it says it is signed. Whatever
// the box's refs/notes/warden holds does not enter into it.
func signedNotes(box *gittest.Repo) noteVerifierFunc {
	return func(note string) ports.ProvenanceResult {
		if strings.HasPrefix(box.Git("cat-file", "-p", note), "signed:") {
			return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
		}
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "warden verify exited 1: unsigned note"}
	}
}

// #206: the box holds an older gate's note for the commit — older tools or
// policy — and warden writes none in this run. That note is not this run's
// proof and must not be pushed as one.
func TestAStaleNoteIsNotPublishedAsThisRunsProof(t *testing.T) {
	repos := newNoteRepos(t)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "an older gate's note", repos.sha)
	h := withRealNotes(t, repos)
	h.proveErr = ports.ErrGatePassedUnpublished // warden wrote and pushed nothing

	r, err := h.engine.Execute(t.Context(), repos.request(t))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err = %v, want a provenance failure", err)
	}
	if got := repos.remoteNote(t); got != "" {
		t.Errorf("the remote holds %s: the stale note was published", got)
	}
	if r.Note != "" {
		t.Errorf("run recorded note %s: a republish would push the stale note", r.Note)
	}
}

// The ordinary case of #193 with a stale note present: warden overwrites it
// in this run and could not push; kiln pushes the new one and records it.
func TestTheNoteThisRunWroteIsPublishedOverAStaleOne(t *testing.T) {
	repos := newNoteRepos(t)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "an older gate's note", repos.sha)
	h := withRealNotes(t, repos)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: this run's note", repos.sha)
		return ports.ErrGatePassedUnpublished
	})

	r, err := h.engine.Execute(t.Context(), repos.request(t))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	written := repos.note(repos.box)
	if got := repos.remoteNote(t); got != written {
		t.Errorf("remote note = %q, want this run's %q", got, written)
	}
	if r.Note != written || r.Phase != run.PhaseSucceeded {
		t.Errorf("note = %q, phase = %s", r.Note, r.Phase)
	}
}

// After a gate, a remote holding some other note for the commit that does not
// verify is not this run's proof reaching it, even when warden reports no
// push failure.
func TestARemoteHoldingAnotherNoteDoesNotConfirmThisRunsGate(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "someone else's note", repos.sha)
	h := withRealNotes(t, repos)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: this run's note", repos.sha)
		return nil
	})

	_, err := h.engine.Execute(t.Context(), repos.request(t))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err = %v, want a provenance failure", err)
	}
	if got := repos.upstream.Git("notes", "--ref=warden", "show", repos.sha); got != "someone else's note" {
		t.Errorf("remote note = %q: it was overwritten", got)
	}
}

// #199: the box verified its own note, and the remote holds a different one
// for the commit. Skipping would turn Kiln / Prove green on a proof that every
// other verifier reads differently: the gate runs instead.
func TestATrustedSkipNeedsTheRemoteToHoldTheVerifiedNote(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "another signer's note", repos.sha)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "the verified note", repos.sha)
	h := withRealNotes(t, repos)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}

	r, _ := h.engine.Execute(t.Context(), repos.request(t))
	if h.proved != 1 || r.Skipped {
		t.Errorf("proved = %d, skipped = %v: a different remote note must not stand in for the gate", h.proved, r.Skipped)
	}
}

// #199: the remote holds the very note the box verified — the run after a
// crash between warden's push and kiln's post — so the skip stands.
func TestATrustedSkipStandsWhenTheRemoteHoldsTheVerifiedNote(t *testing.T) {
	repos := newNoteRepos(t)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "the verified note", repos.sha)
	repos.box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")
	h := withRealNotes(t, repos)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}

	r, err := h.engine.Execute(t.Context(), repos.request(t))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.proved != 0 || !r.Skipped {
		t.Errorf("proved = %d, skipped = %v", h.proved, r.Skipped)
	}
}

// #199: the box's note is replaced while warden verifies it. What was
// verified is no longer what the box holds, so nothing may be skipped on it.
func TestANoteReplacedDuringVerifyIsNotTrusted(t *testing.T) {
	repos := newNoteRepos(t)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "the verified note", repos.sha)
	repos.box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")
	h := withRealNotes(t, repos)
	h.engine.Provenance = verifierFunc(func() ports.ProvenanceResult {
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "a note written meanwhile", repos.sha)
		return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	})

	r, _ := h.engine.Execute(t.Context(), repos.request(t))
	if h.proved != 1 || r.Skipped {
		t.Errorf("proved = %d, skipped = %v: a note other than the verified one was trusted", h.proved, r.Skipped)
	}
}

// #199: the remote's note is replaced after the box verified its own and
// before kiln decides to skip. The decision reads the remote after verify, so
// the replacement is seen and the gate runs.
func TestARemoteNoteReplacedAfterVerifyIsNotTrusted(t *testing.T) {
	repos := newNoteRepos(t)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "the verified note", repos.sha)
	repos.box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")
	h := withRealNotes(t, repos)
	h.engine.Provenance = verifierFunc(func() ports.ProvenanceResult {
		repos.upstream.Git("notes", "--ref=warden", "add", "-f", "-m", "a replacement", repos.sha)
		return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	})

	r, _ := h.engine.Execute(t.Context(), repos.request(t))
	if h.proved != 1 || r.Skipped {
		t.Errorf("proved = %d, skipped = %v: the replaced remote note was trusted", h.proved, r.Skipped)
	}
}

// A local checkout with no remote has nowhere to publish to: a gate there
// stands whatever note it left, as before (#79).
func TestAGateWithNoRemoteNeedsNoNewNote(t *testing.T) {
	repos := newNoteRepos(t)
	repos.box.Git("remote", "remove", "origin")
	h := withRealNotes(t, repos)

	r, err := h.engine.Execute(t.Context(), repos.request(t))
	if err != nil || r.Phase != run.PhaseSucceeded {
		t.Errorf("phase = %s, err = %v", r.Phase, err)
	}
}

// #210 review: the same commit gated twice. Run A's warden published its note;
// run B gates the commit again (a pull request ref after the branch, say),
// writes its own note and cannot push it, and no push may replace A's. A's
// note, verified as that exact object, stands for the commit: the run must
// not stay red, re-gating forever.
func TestARegatedCommitIsSettledByTheRemotesVerifiedNote(t *testing.T) {
	repos := newNoteRepos(t)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: run A", repos.sha)
	repos.box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")
	first := repos.note(repos.box)
	h := withRealNotes(t, repos)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: run B", repos.sha)
		return ports.ErrGatePassedUnpublished
	})

	r, err := h.engine.Execute(t.Context(), repos.request(t))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if r.Phase != run.PhaseSucceeded || h.proved != 1 {
		t.Errorf("phase = %s, proved = %d", r.Phase, h.proved)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionSuccess {
		t.Errorf("prove check = %s", c)
	}
	if got := repos.remoteNote(t); got != first {
		t.Errorf("remote note = %s, want run A's %s untouched", got, first)
	}
}

// #210 review: the gate's own steps share the box's notes, so a note that
// changed during the gate need not be warden's. A test that writes an
// unsigned note, with warden's push failing, must not get it published.
func TestAnUnsignedNoteTheGateWroteIsNotPublished(t *testing.T) {
	repos := newNoteRepos(t)
	h := withRealNotes(t, repos)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-m", "written by a test, not by warden", repos.sha)
		return ports.ErrGatePassedUnpublished
	})

	r, err := h.engine.Execute(t.Context(), repos.request(t))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err = %v, want a provenance failure", err)
	}
	if got := repos.remoteNote(t); got != "" {
		t.Errorf("the remote holds %s: an unverified note was published", got)
	}
	if r.Note != "" {
		t.Errorf("run recorded note %s: a republish would push it", r.Note)
	}
}

// The box's note is replaced while kiln verifies it: what was verified is no
// longer what a push would publish, so nothing is.
func TestANoteReplacedWhileKilnVerifiesItIsNotPublished(t *testing.T) {
	repos := newNoteRepos(t)
	h := withRealNotes(t, repos)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: this run's note", repos.sha)
		return ports.ErrGatePassedUnpublished
	})
	verify := signedNotes(repos.box)
	h.engine.NoteVerifier = noteVerifierFunc(func(note string) ports.ProvenanceResult {
		repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "unsigned, written meanwhile", repos.sha)
		return verify(note)
	})

	if _, err := h.engine.Execute(t.Context(), repos.request(t)); !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err = %v, want a provenance failure", err)
	}
	if got := repos.remoteNote(t); got != "" {
		t.Errorf("the remote holds %s", got)
	}
}

// A remote note that does not verify is a conflict even when this run's own
// note is fine: neither is forced over the other.
func TestAnUnverifiedRemoteNoteIsAConflict(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "an unsigned note", repos.sha)
	h := withRealNotes(t, repos)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: this run's note", repos.sha)
		return ports.ErrGatePassedUnpublished
	})

	_, err := h.engine.Execute(t.Context(), repos.request(t))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) || !strings.Contains(err.Error(), "does not verify") {
		t.Fatalf("err = %v, want a visible conflict", err)
	}
	if got := repos.upstream.Git("notes", "--ref=warden", "show", repos.sha); got != "an unsigned note" {
		t.Errorf("remote note = %q: it was overwritten", got)
	}
}
