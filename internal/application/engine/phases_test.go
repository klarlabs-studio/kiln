package engine

import (
	"context"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// The ledger records the gate's phases as the prover timed them (#192):
// checkout, dependencies carried in, prove.setup, warden and cleanup, each
// apart from the gate's total. A phase that did not run is not recorded.
func TestTheLedgerRecordsTheGatesPhases(t *testing.T) {
	h := newHarness(t)
	h.engine.Prover = ports.ProveFunc(func(_ context.Context, req ports.ProveRequest) error {
		if req.Phases == nil {
			t.Fatal("the engine asked for no phase timings")
		}
		*req.Phases = ports.ProvePhases{
			Checkout: 1200 * time.Millisecond, Setup: 3 * time.Second,
			Warden: 95 * time.Second, Cleanup: 400 * time.Millisecond,
		}
		return nil
	})
	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	tm := r.Timing
	if tm == nil || tm.Checkout != "1.2s" || tm.Setup != "3s" || tm.Warden != "1m35s" || tm.Cleanup != "400ms" {
		t.Fatalf("timing = %+v, want checkout 1.2s, setup 3s, warden 1m35s, cleanup 400ms", tm)
	}
	if tm.Materialize != "" {
		t.Errorf("materialize = %q, want nothing for a phase that did not run", tm.Materialize)
	}
	if tm.Gate == "" {
		t.Error("the gate's total is no longer recorded")
	}
}
