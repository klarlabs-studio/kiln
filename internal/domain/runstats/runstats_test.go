package runstats

import (
	"math"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

var t0 = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)

// at is t0 plus m minutes.
func at(m float64) time.Time { return t0.Add(time.Duration(m * float64(time.Minute))) }

type attempt struct {
	sha, ref         string
	discovered       float64 // minutes; <0 for none (an older ledger)
	queue            string
	start, end       float64
	phase            run.Phase
	cause            run.Cause
	skipped, inconcl bool
	provenBy         string
}

func (a attempt) run() *run.Run {
	r := &run.Run{
		ID: a.sha + a.ref, SHA: a.sha, Ref: a.ref, Repo: "o/r", Event: "push",
		Phase: a.phase, Cause: a.cause, Skipped: a.skipped, ProvenBy: a.provenBy,
		StartedAt: at(a.start), FinishedAt: at(a.end),
	}
	if a.inconcl {
		r.Load = &run.Load{Start: 3.5, Peak: 4}
	}
	if a.queue != "" || a.discovered >= 0 {
		r.Timing = &run.Timing{Queue: a.queue}
		if a.discovered >= 0 {
			r.Timing.Discovered = at(a.discovered).Format(time.RFC3339)
		}
	}
	if a.phase == run.PhaseProving {
		r.FinishedAt = time.Time{}
	}
	return r
}

// The fixture, by hand. Window [0, 240) minutes, 4 hours.
//
//	A: discovered at 0, a first attempt inconclusive (start 5, end 25), a
//	   second attempt passes (start 30, end 50).
//	   Result: passed, 2 attempts, 50 min to result, runner time 20+20 = 40.
//	B: no Discovered (older ledger), queue 10m, start 60, end 70, reused.
//	   Result: reused, 1 attempt, start = 60-10 = 50, so 20 min; runner 10.
//	C: discovered 100, start 100, end 130, failed (the commit).
//	   Result: failed, 1 attempt, 30 min; runner 30.
//	D: discovered 200, start 200, end 290: finishes outside the window.
//	E: still running: no result.
//
// Results in window: A, B, C. Verified (passed or reused): A, B.
// Per hour: 2 verified / 4 h = 0.5.
// Time to verified result: 20, 50. p50 (nearest rank) = 20, p90 = 50.
// Runner minutes per result: (40 + 10 + 30) / 3 = 26.666…
// Retries: A's second attempt = 1. Attempts: 4. Inconclusive: 1 of 4 = 0.25.
func fixture() []*run.Run {
	as := []attempt{
		{sha: "a", ref: "refs/heads/main", discovered: 0, start: 5, end: 25, phase: run.PhaseFailed, cause: run.CauseEnvironment, inconcl: true},
		{sha: "a", ref: "refs/heads/main", discovered: 0, start: 30, end: 50, phase: run.PhaseSucceeded},
		{sha: "b", ref: "refs/pull/2/head", discovered: -1, queue: "10m0s", start: 60, end: 70, phase: run.PhaseSucceeded, skipped: true},
		{sha: "c", ref: "refs/pull/3/head", discovered: 100, start: 100, end: 130, phase: run.PhaseFailed, cause: run.CauseCommit},
		{sha: "d", ref: "refs/pull/4/head", discovered: 200, start: 200, end: 290, phase: run.PhaseSucceeded},
		{sha: "e", ref: "refs/pull/5/head", discovered: 230, start: 230, phase: run.PhaseProving},
	}
	out := make([]*run.Run, len(as))
	for i, a := range as {
		out[i] = a.run()
	}
	return out
}

func TestTheSummaryMatchesTheHandComputedOne(t *testing.T) {
	s := Summarize(fixture(), at(0), at(240))
	if s.Results != 3 || s.Verified != 2 {
		t.Errorf("results %d, verified %d; want 3, 2", s.Results, s.Verified)
	}
	if s.PerHour != 0.5 {
		t.Errorf("per hour %v, want 0.5", s.PerHour)
	}
	if s.P50 != 20*time.Minute || s.P90 != 50*time.Minute {
		t.Errorf("p50 %v, p90 %v; want 20m, 50m", s.P50, s.P90)
	}
	if math.Abs(s.RunnerMinutesPerResult-80.0/3) > 1e-9 {
		t.Errorf("runner minutes per result %v, want 26.67", s.RunnerMinutesPerResult)
	}
	if s.Attempts != 4 || s.Retries != 1 || s.InconclusiveRate != 0.25 {
		t.Errorf("attempts %d, retries %d, inconclusive %v; want 4, 1, 0.25", s.Attempts, s.Retries, s.InconclusiveRate)
	}
	want := map[Outcome]int{Passed: 1, Reused: 1, Failed: 1}
	for o, n := range want {
		if s.ByOutcome[o] != n {
			t.Errorf("%s: %d, want %d (%v)", o, s.ByOutcome[o], n, s.ByOutcome)
		}
	}
}

func TestEachAttemptHasAnOutcomeClass(t *testing.T) {
	for _, tc := range []struct {
		r    run.Run
		want Outcome
	}{
		{run.Run{Phase: run.PhaseSucceeded}, Passed},
		{run.Run{Phase: run.PhaseSucceeded, Skipped: true}, Reused},
		{run.Run{Phase: run.PhaseSucceeded, Skipped: true, ProvenBy: "p"}, ReusedTree},
		{run.Run{Phase: run.PhaseSucceeded, Skipped: true, Republished: true}, Republished},
		{run.Run{Phase: run.PhaseFailed, Cause: run.CauseCommit}, Failed},
		{run.Run{Phase: run.PhaseFailed, Cause: run.CauseProvenance}, PublishFailed},
		{run.Run{Phase: run.PhaseFailed, Cause: run.CauseEnvironment, Load: &run.Load{}}, Inconclusive},
		{run.Run{Phase: run.PhaseFailed, Cause: run.CauseEnvironment}, Environment},
		{run.Run{Phase: run.PhaseFailed, Cause: "superseded"}, Superseded},
		{run.Run{Phase: run.PhaseFailed}, Environment}, // an older ledger
	} {
		r := tc.r
		if got := OutcomeOf(&r); got != tc.want {
			t.Errorf("%+v: %s, want %s", tc.r, got, tc.want)
		}
	}
}

// An empty window, or one with no verified result, has no percentiles and
// does not divide by zero.
func TestAnEmptyWindowIsZero(t *testing.T) {
	s := Summarize(nil, at(0), at(60))
	if s.Results != 0 || s.P50 != 0 || s.PerHour != 0 || s.RunnerMinutesPerResult != 0 || s.InconclusiveRate != 0 {
		t.Errorf("%+v", s)
	}
}

// Review of #251 (follow-up): a commit whose last attempt was superseded (its
// head moved on) is not a result: nobody waits for that commit's verdict, so
// it is counted apart, never as a result or a failure. Its attempts ran, so
// their runner time, retries and outcomes still count, as the cost of the
// results there were.
//
//	P: passed, start 0, end 10.
//	S: superseded twice, 0-5 and 10-20; 15 runner minutes.
//	Results 1 (P), Verified 1, Superseded 1, Attempts 3, Retries 1,
//	runner minutes per result (10 + 15) / 1 = 25.
func TestASupersededCommitIsNoResultButItsWorkCounts(t *testing.T) {
	runs := []*run.Run{
		attempt{sha: "p", ref: "refs/heads/main", discovered: 0, start: 0, end: 10, phase: run.PhaseSucceeded}.run(),
		attempt{sha: "s", ref: "refs/pull/1/head", discovered: 0, start: 0, end: 5, phase: run.PhaseFailed, cause: "superseded"}.run(),
		attempt{sha: "s", ref: "refs/pull/1/head", discovered: 0, start: 10, end: 20, phase: run.PhaseFailed, cause: "superseded"}.run(),
	}
	s := Summarize(runs, at(0), at(60))
	if s.Results != 1 || s.Verified != 1 || s.Superseded != 1 {
		t.Errorf("results %d, verified %d, superseded %d: want 1, 1, 1", s.Results, s.Verified, s.Superseded)
	}
	if s.ByOutcome[Superseded] != 0 {
		t.Errorf("a superseded commit counted among results by outcome: %v", s.ByOutcome)
	}
	if s.Attempts != 3 || s.Retries != 1 {
		t.Errorf("attempts %d, retries %d: want 3, 1", s.Attempts, s.Retries)
	}
	if math.Abs(s.RunnerMinutesPerResult-25) > 1e-9 {
		t.Errorf("runner minutes per result %v, want 25", s.RunnerMinutesPerResult)
	}
}

// The outcome classes and triggers are the stats' words: written out, so a
// placeholder value cannot pass (#192).
func TestOutcomeClassesAndTriggersAreNamedInWords(t *testing.T) {
	for o, want := range map[Outcome]string{
		Passed: "passed", Reused: "reused_note", ReusedTree: "reused_tree", Republished: "republished",
		Failed: "failed", Inconclusive: "inconclusive", PublishFailed: "publish_failed",
		Superseded: "superseded", Environment: "environment",
	} {
		if string(o) != want {
			t.Errorf("outcome %q, want %q", o, want)
		}
	}
	for _, o := range []Outcome{Reused, ReusedTree, Republished} {
		if !o.Verified() {
			t.Errorf("%s is not counted as verified", o)
		}
	}
}

// Attempts are counted by why they ran: a first attempt, a retry after the
// commit's failure, after the box's, and so on; one recorded before #192
// had no trigger.
func TestAttemptsAreCountedByTrigger(t *testing.T) {
	at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	mk := func(sha string, trigger run.Trigger, phase run.Phase, cause run.Cause, end time.Duration) *run.Run {
		r := &run.Run{SHA: sha, Ref: "refs/heads/main", Repo: "o/r", Phase: phase, Cause: cause, Trigger: trigger}
		r.StartedAt = at.Add(end - time.Minute)
		r.FinishedAt = at.Add(end)
		return r
	}
	runs := []*run.Run{
		mk("a", "first", run.PhaseFailed, run.CauseEnvironment, 0),
		mk("a", "retry_environment", run.PhaseSucceeded, "", time.Hour),
		mk("b", "first", run.PhaseSucceeded, "", time.Hour),
		mk("c", "", run.PhaseSucceeded, "", time.Hour),
	}
	s := Summarize(runs, at.Add(-time.Hour), at.Add(2*time.Hour))
	want := map[string]int{"first": 2, "retry_environment": 1, "unrecorded": 1}
	for k, n := range want {
		if s.Triggers[k] != n {
			t.Errorf("triggers[%q] = %d, want %d (%v)", k, s.Triggers[k], n, s.Triggers)
		}
	}
}
