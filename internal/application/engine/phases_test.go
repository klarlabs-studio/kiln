package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/domain/runstats"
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

// warden's step timings reach the ledger with the run (#192), a failing
// gate's included: those are the useful ones. An untrusted run's are
// marked as such.
func TestTheLedgerRecordsWardensStepTimings(t *testing.T) {
	ms := int64(1500)
	for name, c := range map[string]struct {
		fail      bool
		untrusted bool
	}{"passing gate": {}, "failing gate": {fail: true}, "untrusted run": {untrusted: true}} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.engine.Prover = ports.ProveFunc(func(_ context.Context, req ports.ProveRequest) error {
				*req.Phases = ports.ProvePhases{
					Warden:         2 * time.Second,
					Steps:          []run.StepTiming{{Step: "lint", Batch: 1, Status: "pass", Outcome: "executed", DurationMS: &ms}},
					Batches:        []run.BatchTiming{{Index: 1, DurationMS: 1600}},
					StepsUntrusted: c.untrusted,
				}
				if c.fail {
					return ports.ErrGateFailed
				}
				return nil
			})
			r, _ := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
			tm := r.Timing
			if tm == nil || len(tm.Steps) != 1 || tm.Steps[0].Step != "lint" || *tm.Steps[0].DurationMS != 1500 ||
				len(tm.Batches) != 1 || tm.StepsUntrusted != c.untrusted {
				t.Fatalf("timing = %+v", tm)
			}
		})
	}
}

// A gate that passed before a build or publish failed is a failed run and a
// passed gate (#331 review): the gate's own verdict is what the steps carry,
// and the step statistics count no failed gate for it.
func TestAPassedGateBeforeAFailedPublishRecordsAPassedGate(t *testing.T) {
	h := newHarness(t)
	ms := int64(10)
	h.engine.Prover = ports.ProveFunc(func(_ context.Context, req ports.ProveRequest) error {
		*req.Phases = ports.ProvePhases{Warden: time.Second, StepsGate: "passed",
			Steps: []run.StepTiming{{Step: "lint", Batch: 1, Status: "pass", Outcome: "executed", DurationMS: &ms}}}
		return nil
	})
	h.engine.Publisher = ports.PublishFunc(func(context.Context, ports.PublishRequest) (ports.PublishResult, error) {
		return ports.PublishResult{}, errors.New("registry refused the push")
	})
	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err == nil || r.Phase != run.PhaseFailed {
		t.Fatalf("Execute = %v, phase %s: want the publish to fail the run", err, r.Phase)
	}
	if r.Timing == nil || r.Timing.StepsGate != "passed" {
		t.Fatalf("timing = %+v, want the gate recorded as passed", r.Timing)
	}
	if s := runstats.SummarizeSteps([]*run.Run{r}, r.StartedAt.Add(-time.Minute), r.FinishedAt.Add(time.Minute), false); s.GateFailed != 0 {
		t.Errorf("a passed gate before a failed publish counted as a failed gate: %+v", s)
	}
}

// The gate's peak memory reaches the run, a failing gate's too, and a run
// without secrets keeps its mark (#192).
func TestTheGatesPeakMemoryReachesTheRun(t *testing.T) {
	for name, c := range map[string]struct {
		err       error
		untrusted bool
	}{
		"passed":    {},
		"failed":    {err: ports.ErrGateFailed},
		"untrusted": {untrusted: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.engine.Prover = ports.ProveFunc(func(_ context.Context, req ports.ProveRequest) error {
				*req.Phases = ports.ProvePhases{Warden: time.Second, PeakRSS: 3 << 30, PeakRSSUntrusted: c.untrusted}
				return c.err
			})
			r, _ := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
			if r.Timing == nil || r.Timing.PeakRSS != 3<<30 || r.Timing.PeakRSSUntrusted != c.untrusted {
				t.Errorf("timing %+v, want the peak 3 GiB, untrusted %v", r.Timing, c.untrusted)
			}
		})
	}
}
