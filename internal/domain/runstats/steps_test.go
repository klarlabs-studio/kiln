package runstats

import (
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

func ms(v int64) *int64 { return &v }

// timed is a finished run with warden's step timings, its Warden phase
// warden long.
func timed(id string, phase run.Phase, untrusted bool, warden string, batches []int64, steps ...run.StepTiming) *run.Run {
	r := &run.Run{ID: id, SHA: id, Ref: "refs/heads/main", Phase: phase, StartedAt: at(0), FinishedAt: at(10),
		Timing: &run.Timing{Warden: warden, Steps: steps, StepsUntrusted: untrusted}}
	for i, b := range batches {
		r.Timing.Batches = append(r.Timing.Batches, run.BatchTiming{Index: i + 1, DurationMS: b})
	}
	return r
}

func step(name, status, outcome string, d *int64) run.StepTiming {
	return run.StepTiming{Step: name, Batch: 1, Status: status, Outcome: outcome, DurationMS: d}
}

// Step statistics over a hand-computed fixture (#192): per step, p50 and
// p90 of the measured durations (nearest rank), how often it ran, did not
// execute, was never reached, and in how many failing runs; and the
// batches' share of the Warden phase. Untrusted runs are kept apart (#192
// review), and runs without steps are left out.
func TestStepStatisticsMatchAHandComputedLedger(t *testing.T) {
	runs := []*run.Run{
		// lint: 100, 300, 200 (executed), then cached at 0 in r4.
		timed("r1", run.PhaseSucceeded, false, "1s", []int64{400, 500},
			step("lint", "pass", "executed", ms(100)), step("test", "pass", "executed", ms(600))),
		timed("r2", run.PhaseFailed, false, "2s", []int64{1000, 800},
			step("lint", "pass", "executed", ms(300)), step("test", "fail", "executed", ms(1400))),
		timed("r3", run.PhaseSucceeded, false, "1s", []int64{900},
			step("lint", "pass", "executed", ms(200)), step("test", "pass", "predicted", ms(0))),
		timed("r4", run.PhaseFailed, false, "1s", []int64{500},
			step("lint", "fail", "cached", ms(0)), step("test", "not_run", "", nil)),
		// An untrusted run: apart.
		timed("f1", run.PhaseSucceeded, true, "1s", []int64{100}, step("lint", "pass", "executed", ms(9))),
		// No steps recorded: left out.
		{ID: "old", SHA: "old", Phase: run.PhaseSucceeded, StartedAt: at(0), FinishedAt: at(10), Timing: &run.Timing{Warden: "5s"}},
	}
	s := SummarizeSteps(runs, at(0), at(60), false)
	if s.Runs != 4 || s.FailedRuns != 2 {
		t.Fatalf("runs %d, failed %d; want 4 runs, 2 failed", s.Runs, s.FailedRuns)
	}
	// Batches: 900 + 1800 + 900 + 500 = 4100 ms of a 5 s Warden phase.
	if s.BatchShare < 0.819 || s.BatchShare > 0.821 {
		t.Errorf("batch share %.3f, want 0.82", s.BatchShare)
	}
	byName := map[string]StepStat{}
	for _, st := range s.Steps {
		byName[st.Step] = st
	}
	// lint durations 0, 100, 200, 300: p50 = 100 (rank 2), p90 = 300 (rank 4).
	lint := byName["lint"]
	if lint.Runs != 4 || lint.Executed != 3 || lint.NotExecuted != 1 || lint.NotReached != 0 || lint.FailedRuns != 2 ||
		lint.P50 != 100*time.Millisecond || lint.P90 != 300*time.Millisecond {
		t.Errorf("lint = %+v", lint)
	}
	// test durations 0, 600, 1400: p50 = 600, p90 = 1400; one not reached.
	test := byName["test"]
	if test.Runs != 4 || test.Executed != 2 || test.NotExecuted != 1 || test.NotReached != 1 || test.FailedRuns != 2 ||
		test.P50 != 600*time.Millisecond || test.P90 != 1400*time.Millisecond {
		t.Errorf("test = %+v", test)
	}
	// The untrusted run, apart.
	u := SummarizeSteps(runs, at(0), at(60), true)
	if u.Runs != 1 || len(u.Steps) != 1 || u.Steps[0].P50 != 9*time.Millisecond {
		t.Errorf("untrusted = %+v", u)
	}
	// Outside the window: nothing.
	if out := SummarizeSteps(runs, at(20), at(60), false); out.Runs != 0 {
		t.Errorf("runs finished before the window counted: %+v", out)
	}
}
