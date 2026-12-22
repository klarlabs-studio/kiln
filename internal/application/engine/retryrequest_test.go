package engine

import (
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// An operator's retry request (ADR 0018) runs the gate again: it never
// takes the provenance skip, even where the commit's own note would let it.
// The run records the request and why it ran.
func TestARequestedRunSkipsNoGateAndRecordsTheRequest(t *testing.T) {
	h := newHarness(t)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "the note is signed by a trusted key"}
	asked := &run.RetryRequest{ID: "0123456789abcdef0123456789abcdef", Repository: "klarlabs-studio/kiln",
		Commit: sha, Reason: "the disk was full", RequestedAt: time.Now().Add(-time.Minute), UID: 501}

	rq := req(t, isolation.EventPush, false, "refs/heads/main")
	rq.Retry = asked
	r, err := h.engine.Execute(t.Context(), rq)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.proved != 1 || r.Skipped {
		t.Errorf("proved %d, skipped %v: a requested run must run the gate", h.proved, r.Skipped)
	}
	if string(r.Trigger) != "requested" || r.Retry == nil || r.Retry.ID != asked.ID || r.Retry.UID != 501 {
		t.Errorf("trigger %q, retry %+v", r.Trigger, r.Retry)
	}

	// Without a request the same verdict skips, as before.
	h2 := newHarness(t)
	h2.verdict = h.verdict
	r2, _ := h2.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if h2.proved != 0 || !r2.Skipped || r2.Retry != nil {
		t.Errorf("without a request: proved %d, skipped %v, retry %+v", h2.proved, r2.Skipped, r2.Retry)
	}
}

// Neither does it take a proof another commit lends: the tree key's reuse is
// refused, and the run's own gate still records its tree-scoped proof.
func TestARequestedRunTakesNoLentProof(t *testing.T) {
	h, _ := treeHarness(t, reusable())
	rq := proveOnly(t, isolation.EventPush, false, "refs/heads/main")
	rq.Retry = &run.RetryRequest{ID: "fedcba9876543210fedcba9876543210", Repository: "klarlabs-studio/kiln", Commit: sha}
	r, err := h.engine.Execute(t.Context(), rq)
	h.assertGated(t, r, err)
	if r.ProvenBy != "" {
		t.Errorf("proven by %q: a requested run took another commit's proof", r.ProvenBy)
	}
	if h.lastProve.TreeRunner != runnerID {
		t.Errorf("tree runner %q: the requested gate should still record its tree-scoped proof", h.lastProve.TreeRunner)
	}
}
