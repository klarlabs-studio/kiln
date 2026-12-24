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
	gate := "passed"
	if phase == run.PhaseFailed {
		gate = "failed"
	}
	r := &run.Run{ID: id, SHA: id, Ref: "refs/heads/main", Phase: phase, StartedAt: at(0), FinishedAt: at(10),
		Timing: &run.Timing{Warden: warden, Steps: steps, StepsUntrusted: untrusted, StepsGate: gate}}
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
		// The gate passed and the build after it failed: a failed run, not a
		// failed gate (#331 review).
		gatePassed("b1", run.PhaseFailed, "passed", step("pack", "pass", "executed", ms(50))),
		// A gate with no verdict (a held lock, a missing tool): neither.
		gatePassed("i1", run.PhaseFailed, "inconclusive", step("pack", "pass", "executed", ms(70))),
		// No steps recorded: left out.
		{ID: "old", SHA: "old", Phase: run.PhaseSucceeded, StartedAt: at(0), FinishedAt: at(10), Timing: &run.Timing{Warden: "5s"}},
	}
	s := SummarizeSteps(runs, at(0), at(60), false)
	if s.Runs != 6 || s.GateFailed != 2 || s.GateInconclusive != 1 {
		t.Fatalf("runs %d, gate failed %d, inconclusive %d; want 6 runs, 2 failed gates, 1 inconclusive",
			s.Runs, s.GateFailed, s.GateInconclusive)
	}
	if pack := s.Steps[len(s.Steps)-1]; pack.Step != "pack" || pack.Runs != 2 || pack.GateFailed != 0 || pack.GateInconclusive != 1 {
		t.Errorf("pack = %+v: a passing gate before a failed build is no failed gate", pack)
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
	if lint.Runs != 4 || lint.Executed != 3 || lint.NotExecuted != 1 || lint.NotReached != 0 || lint.GateFailed != 2 ||
		lint.P50 != 100*time.Millisecond || lint.P90 != 300*time.Millisecond {
		t.Errorf("lint = %+v", lint)
	}
	// test durations 0, 600, 1400: p50 = 600, p90 = 1400; one not reached.
	test := byName["test"]
	if test.Runs != 4 || test.Executed != 2 || test.NotExecuted != 1 || test.NotReached != 1 || test.GateFailed != 2 ||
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

// gatePassed is a run whose gate gave verdict and whose run ended in phase,
// with no batches or Warden phase recorded.
func gatePassed(id string, phase run.Phase, verdict string, steps ...run.StepTiming) *run.Run {
	return &run.Run{ID: id, SHA: id, Ref: "refs/heads/main", Phase: phase, StartedAt: at(0), FinishedAt: at(10),
		Timing: &run.Timing{Steps: steps, StepsGate: verdict}}
}

// #358: an advisory step (warden 0.51.0) is counted as advisory: neither
// executed nor passed without its work, and never a failure of its own.
func TestAnAdvisoryStepIsCountedApart(t *testing.T) {
	runs := []*run.Run{
		timed("r1", run.PhaseSucceeded, false, "1s", []int64{400},
			step("lint", "pass", "executed", ms(100)), step("review", "advisory", "advisory", ms(300))),
		timed("r2", run.PhaseSucceeded, false, "1s", []int64{400},
			step("lint", "pass", "executed", ms(100)), step("review", "advisory", "advisory", ms(200))),
	}
	s := SummarizeSteps(runs, at(-1), at(100), false)
	for _, st := range s.Steps {
		if st.Step != "review" {
			continue
		}
		if st.Advisory != 2 || st.Executed != 0 || st.NotExecuted != 0 || st.GateFailed != 0 {
			t.Errorf("review = %+v, want 2 advisory and nothing else", st)
		}
		return
	}
	t.Fatal("no review step")
}

// warden ADR 0019: a step counts as failed when it failed, errored or timed
// out; one whose status or outcome kiln did not know counts as unknown,
// never as executed, skipped or passed. A record from before ADR 0019 kept
// such a word as "" (#358), and counts as unknown too.
func TestAFailedTimedOutOrUnknownStepIsCounted(t *testing.T) {
	runs := []*run.Run{
		timed("r1", run.PhaseFailed, false, "1s", []int64{400}, step("slow", "fail", "executed", ms(100))),
		timed("r2", run.PhaseFailed, false, "1s", []int64{400}, step("slow", "error", "executed", ms(100))),
		timed("r3", run.PhaseFailed, false, "1s", []int64{400}, step("slow", "timed_out", "executed", ms(900))),
		timed("r4", run.PhaseSucceeded, false, "1s", []int64{400}, step("slow", "pass", "unknown", ms(100))),
		timed("r5", run.PhaseSucceeded, false, "1s", []int64{400}, step("slow", "unknown", "executed", ms(100))),
		timed("r6", run.PhaseSucceeded, false, "1s", []int64{400}, step("slow", "", "", ms(100))),
		timed("r7", run.PhaseSucceeded, false, "1s", []int64{400}, step("slow", "pass", "executed", ms(100))),
	}
	s := SummarizeSteps(runs, at(-1), at(100), false)
	if len(s.Steps) != 1 {
		t.Fatalf("steps = %+v", s.Steps)
	}
	if st := s.Steps[0]; st.Runs != 7 || st.Failed != 3 || st.Unknown != 3 || st.Executed != 4 || st.NotExecuted != 0 {
		t.Errorf("slow = %+v, want 7 runs: 3 failed, 3 unknown, 4 executed, none skipped", st)
	}
}

// A step whose status kiln did not know counts only as unknown, whatever its
// outcome: one warden says it executed is not shown as executed (warden ADR
// 0019 review).
func TestAStepWithAnUnknownStatusCountsOnlyAsUnknown(t *testing.T) {
	runs := []*run.Run{
		timed("r1", run.PhaseSucceeded, false, "1s", []int64{400}, step("slow", "unknown", "executed", ms(100))),
		timed("r2", run.PhaseSucceeded, false, "1s", []int64{400}, step("slow", "unknown", "cached", ms(0))),
		timed("r3", run.PhaseSucceeded, false, "1s", []int64{400}, step("slow", "unknown", "advisory", ms(100))),
	}
	s := SummarizeSteps(runs, at(-1), at(100), false)
	if len(s.Steps) != 1 {
		t.Fatalf("steps = %+v", s.Steps)
	}
	st := s.Steps[0]
	if st.Runs != 3 || st.Unknown != 3 || st.Executed != 0 || st.NotExecuted != 0 || st.Advisory != 0 ||
		st.NotReached != 0 || st.Failed != 0 {
		t.Errorf("slow = %+v, want 3 runs, all unknown and nothing else", st)
	}
}
