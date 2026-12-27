package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// remoteNotes is a scripted answer to "has the note reached the remote":
// published means the remote holds the box's note, whichever gate wrote it.
// Each gate writes a new note, and warden posts its own status, so kiln never
// pushes one itself in a gate run.
type remoteNotes struct {
	published bool
	err       error
	asked     int
	remote    string
	gates     int
	// remoteNote, when set, is the remote's note for the commit, whatever
	// the box holds.
	remoteNote string
}

func (n *remoteNotes) Published(_ context.Context, _, remote, _ string) (bool, error) {
	n.asked++
	n.remote = remote
	return n.published, n.err
}

func (n *remoteNotes) LocalNote(context.Context, string, string) (string, error) {
	if n.gates == 0 {
		return "", nil
	}
	return fmt.Sprintf("note-of-gate-%d", n.gates), nil
}

func (n *remoteNotes) PushNote(context.Context, string, string, string, string) error {
	return errors.New("remoteNotes: kiln does not push where warden posts its status")
}

func (n *remoteNotes) RemoteNoteMatches(context.Context, string, string, string, string) (bool, error) {
	return n.published, n.err
}

func (n *remoteNotes) RemoteNote(context.Context, string, string, string) (string, error) {
	if n.remoteNote != "" {
		return n.remoteNote, nil
	}
	if !n.published {
		return "", n.err
	}
	return n.LocalNote(context.Background(), "", "")
}

func (n *remoteNotes) WardenPostsStatus(context.Context, string, string) (bool, error) {
	return true, nil
}

func withNotes(h *harness, n *remoteNotes) *harness {
	h.engine.Notes, h.engine.Republisher = n, n
	h.onProve = func() { n.gates++ }
	return h
}

// #79: warden passed the gate, wrote its note, and could not push it — so it
// never posted warden/gate either, and exited 0. Kiln recorded a success, and
// every later tick skipped the commit as "already built" while the pull
// request waited forever on a status nobody would post.
func TestAPassingGateWhoseNoteNeverReachedTheRemoteFailsTheRun(t *testing.T) {
	h := withNotes(newHarness(t), &remoteNotes{published: false})

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/605/head"))

	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err = %v, want ErrProvenanceUnpublished", err)
	}
	if r.Phase != run.PhaseFailed {
		t.Errorf("phase = %s: a run whose provenance is local-only must not be recorded as built", r.Phase)
	}
	if r.Cause != run.CauseProvenance {
		t.Errorf("cause = %q, want %q", r.Cause, run.CauseProvenance)
	}
	if AlreadyBuilt(h.store, sha, "refs/pull/605/head") {
		t.Error("the ledger says built, which is the state that stalled #79")
	}

	// The check ends, and says why, in words the pull request's author can act on.
	c, ok := h.checks.Conclusions(ports.NameProve)
	if !ok || c != ports.ConclusionFailure {
		t.Errorf("prove check = %s (completed %v), want a definite failure", c, ok)
	}
	summary := h.checks.Summary(ports.NameProve)
	for _, want := range []string{"not on origin", "retries", "refs/notes/warden"} {
		if !strings.Contains(summary, want) {
			t.Errorf("check summary is missing %q:\n%s", want, summary)
		}
	}
}

func TestAPassingGateWhoseNoteReachedTheRemoteSucceeds(t *testing.T) {
	notes := &remoteNotes{published: true}
	h := withNotes(newHarness(t), notes)

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if r.Phase != run.PhaseSucceeded || h.published != 1 {
		t.Errorf("phase = %s, published = %d", r.Phase, h.published)
	}
	if notes.asked != 1 || notes.remote != "origin" {
		t.Errorf("asked %d times about %q, want once about origin", notes.asked, notes.remote)
	}
}

// An artifact whose source provenance exists on one machine is not one anybody
// else can verify. Publishing it would ship exactly what kiln promises not to.
func TestAnUnpublishedNoteStopsThePublish(t *testing.T) {
	h := withNotes(newHarness(t), &remoteNotes{published: false})

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err == nil {
		t.Fatal("want a failure")
	}
	if h.published != 0 {
		t.Error("published an image whose provenance only the box holds")
	}
}

// Not being able to look is not the same as the note being missing, but
// neither is evidence that it is there.
func TestAnUnanswerableRemoteIsReportedAsUnconfirmed(t *testing.T) {
	h := withNotes(newHarness(t), &remoteNotes{err: errors.New("ssh: Host key verification failed")})

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))

	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err = %v, want ErrProvenanceUnpublished", err)
	}
	if !strings.Contains(h.checks.Summary(ports.NameProve), "Host key verification failed") {
		t.Errorf("the transport error must reach the check:\n%s", h.checks.Summary(ports.NameProve))
	}
}

// A fork's gate runs with nothing to sign or push with: no note of its is
// expected anywhere, and asking would fail every fork pull request.
func TestAForkPullRequestIsNotAskedForAPublishedNote(t *testing.T) {
	notes := &remoteNotes{published: false}
	h := withNotes(newHarness(t), notes)

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/7/head")); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if notes.asked != 0 {
		t.Error("asked whether a fork's note was published")
	}
}

// #607's second half: a trusted note is the skip's whole justification, but a
// note only the box holds justifies nothing to anybody else — and skipping is
// what kept warden from ever running again to post its status.
func TestATrustedNoteThatIsOnlyLocalDoesNotSkipTheGate(t *testing.T) {
	notes := &remoteNotes{published: false}
	h := withNotes(newHarness(t), notes)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	// The re-prove is what publishes it: warden pushes the note it writes.
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		notes.gates++
		notes.published = true
		return nil
	})

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/607/head"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.proved != 1 || r.Skipped {
		t.Errorf("proved = %d, skipped = %v: a local-only note must not stand in for the gate", h.proved, r.Skipped)
	}
}

func TestATrustedPublishedNoteStillSkipsTheGate(t *testing.T) {
	h := withNotes(newHarness(t), &remoteNotes{published: true, gates: 1})
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.proved != 0 || !r.Skipped {
		t.Errorf("proved = %d, skipped = %v: a published trusted note is what the skip is for", h.proved, r.Skipped)
	}
}

// The retry after a publication failure must run warden again even when the
// note has since reached the remote — #607's note was published as a side
// effect of a later run — because warden posts warden/gate only from a run in
// which it published the note itself. Skipping is how #607 stayed blocked.
func TestTheRetryAfterAPublicationFailureReprovesEvenIfTheNoteArrived(t *testing.T) {
	notes := &remoteNotes{published: false}
	h := withNotes(newHarness(t), notes)
	ref := "refs/pull/607/head"
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, ref)); err == nil {
		t.Fatal("first run: want the publication failure")
	}

	notes.published = true
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	h.proved = 0

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, ref))
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if h.proved != 1 || r.Skipped {
		t.Errorf("proved = %d, skipped = %v: the recovery must let warden run and post its status", h.proved, r.Skipped)
	}
	if !AlreadyBuilt(h.store, sha, ref) {
		t.Error("a recovered run must settle the commit")
	}
}

// Recovery has to come back on its own, and not spin: a publication failure is
// not the commit's fault. Under the same inputs it is retried at once by
// republishing the proof (#188); the gate is the fallback, on the backoff,
// once the inputs have changed.
func TestAPublicationFailureIsRetriedByRepublishing(t *testing.T) {
	h := withNoteBox(t, &noteBox{pushErr: errors.New("could not resolve host")})
	ref := "refs/pull/605/head"
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, ref)); err == nil {
		t.Fatal("want the publication failure")
	}
	inputs := h.engine.Inputs(pipeline(t))

	if v, _ := Decide(h.store, sha, ref, time.Now(), inputs); v != Republish {
		t.Errorf("immediately after: verdict = %v, want Republish", v)
	}
	// Without the note's id recorded there is nothing to republish: the
	// gate, on the backoff. A note that does not verify is never recorded.
	h2 := withNotes(newHarness(t), &remoteNotes{published: false})
	h2.noteVerdict = ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "unsigned"}
	if _, err := h2.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, ref)); err == nil {
		t.Fatal("want the publication failure")
	}
	if v, _ := Decide(h2.store, sha, ref, time.Now(), inputs); v != Backoff {
		t.Errorf("no recorded note: verdict = %v, want Backoff", v)
	}
	if v, _ := Decide(h.store, sha, ref, time.Now(), "changed"); v != Backoff {
		t.Errorf("changed inputs, immediately after: verdict = %v, want Backoff", v)
	}
	if v, _ := Decide(h.store, sha, ref, time.Now().Add(RetryBase+time.Minute), "changed"); v != Build {
		t.Errorf("changed inputs, after the first backoff: verdict = %v, want Build", v)
	}
}

// `kiln run` in a fresh local repository has no remote: nothing to publish to,
// and failing there would make the first run anybody tries a red one.
func TestALocalCheckoutWithNoRemoteIsNotAPublicationFailure(t *testing.T) {
	h := withNotes(newHarness(t), &remoteNotes{err: fmt.Errorf("provenance: %w \"origin\"", ports.ErrNoRemote)})

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if r.Phase != run.PhaseSucceeded {
		t.Errorf("phase = %s", r.Phase)
	}
}

// warden 0.33.1 and later say the same thing #79 was about with an exit code
// instead of a zero: 4, "the gate passed, the note is not published". kiln
// read 4 as the gate rejecting the change. The first onboarding run found it
// three ways: a fresh repository with no remote (warden exits 4 there too) got
// a red "gate failed" on its first `kiln run`; a same-repository pull request
// whose push failed was charged to the commit and retried once a day; and a
// fork's gate, which has nothing to push with, would fail every time.
func TestAGatePassedButUnpublishedIsNotAGateFailure(t *testing.T) {
	unpublished := fmt.Errorf("%w: warden run pre-push --attest-only: exit 4", ports.ErrGatePassedUnpublished)

	t.Run("no remote at all", func(t *testing.T) {
		h := withNotes(newHarness(t), &remoteNotes{err: fmt.Errorf("provenance: %w \"origin\"", ports.ErrNoRemote)})
		h.proveErr = unpublished

		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if r.Phase != run.PhaseSucceeded {
			t.Errorf("phase = %s", r.Phase)
		}
	})

	t.Run("a fork, which publishes nothing", func(t *testing.T) {
		h := withNotes(newHarness(t), &remoteNotes{published: false})
		h.proveErr = unpublished

		if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/7/head")); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionSuccess {
			t.Errorf("prove check = %s, want success", c)
		}
	})

	t.Run("a remote the note did not reach", func(t *testing.T) {
		h := withNotes(newHarness(t), &remoteNotes{published: false})
		h.proveErr = unpublished

		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/1/head"))
		if !errors.Is(err, ports.ErrProvenanceUnpublished) {
			t.Fatalf("err = %v, want ErrProvenanceUnpublished", err)
		}
		if errors.Is(err, ports.ErrGateFailed) || r.Cause == run.CauseCommit {
			t.Errorf("cause = %q: the commit passed its gate and must not be charged with failing it", r.Cause)
		}
		if r.Cause != run.CauseProvenance {
			t.Errorf("cause = %q, want %q", r.Cause, run.CauseProvenance)
		}
	})

	t.Run("a remote that has it after all", func(t *testing.T) {
		h := withNotes(newHarness(t), &remoteNotes{published: true})
		h.proveErr = unpublished

		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if r.Phase != run.PhaseSucceeded || h.published != 1 {
			t.Errorf("phase = %s, published = %d", r.Phase, h.published)
		}
	})
}
