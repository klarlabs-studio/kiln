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

// remoteNotes is a scripted answer to "has the note reached the remote".
type remoteNotes struct {
	published bool
	err       error
	asked     int
	remote    string
}

func (n *remoteNotes) Published(_ context.Context, _, remote, _ string) (bool, error) {
	n.asked++
	n.remote = remote
	return n.published, n.err
}

func withNotes(h *harness, n *remoteNotes) *harness {
	h.engine.Notes = n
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
	h := withNotes(newHarness(t), &remoteNotes{published: true})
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
// not the commit's fault, so it is retried on the box's backoff, not settled.
func TestAPublicationFailureIsRetriedOnTheBackoff(t *testing.T) {
	h := withNotes(newHarness(t), &remoteNotes{published: false})
	ref := "refs/pull/605/head"
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, ref)); err == nil {
		t.Fatal("want the publication failure")
	}
	inputs := h.engine.Inputs(pipeline(t))

	if v, _ := Decide(h.store, sha, ref, time.Now(), inputs); v != Backoff {
		t.Errorf("immediately after: verdict = %v, want Backoff", v)
	}
	if v, _ := Decide(h.store, sha, ref, time.Now().Add(RetryBase+time.Minute), inputs); v != Build {
		t.Errorf("after the first backoff: verdict = %v, want Build", v)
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
