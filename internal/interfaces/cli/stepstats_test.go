package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// `kiln status --stats --steps` shows warden's per-step timing (#192):
// per step p50/p90, how often it did not execute and how many of the runs
// failed; untrusted runs on a line of their own, out of the main figures.
func TestStatusStatsStepsShowsWardensStepTiming(t *testing.T) {
	repo := repoWith(t, "")
	ledger := store.NewFile(filepath.Join(repo.Dir, ".kiln", "state.json"))
	now := time.Now().UTC().Truncate(time.Second)
	d := func(v int64) *int64 { return &v }
	save := func(id string, phase run.Phase, untrusted bool, lint, test *int64, testOutcome string) {
		t.Helper()
		r := &run.Run{
			ID: id, SHA: id, Ref: "refs/heads/main", Repo: "o/r", Event: "push", Phase: phase,
			StartedAt: now.Add(-20 * time.Minute), FinishedAt: now.Add(-10 * time.Minute),
			Timing: &run.Timing{Warden: "2s", StepsUntrusted: untrusted,
				Batches: []run.BatchTiming{{Index: 1, DurationMS: 1500}},
				Steps: []run.StepTiming{
					{Step: "lint", Batch: 1, Status: "pass", Outcome: "executed", DurationMS: lint},
					{Step: "test", Batch: 1, Status: "pass", Outcome: testOutcome, DurationMS: test},
				}},
		}
		if phase == run.PhaseFailed {
			r.Cause = run.CauseCommit
			r.Timing.StepsGate = "failed"
		} else {
			r.Timing.StepsGate = "passed"
		}
		if err := ledger.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	save("a", run.PhaseSucceeded, false, d(100), d(900), "executed")
	save("b", run.PhaseFailed, false, d(300), d(0), "cached")
	save("f", run.PhaseSucceeded, true, d(5), d(5), "executed")

	text, errOut, code := capture(t, "status", "--stats", "--steps", "--window", "4h")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	for _, want := range []string{
		"steps      2 runs with warden's step timings (the gate failed in 1, was inconclusive in 0); batches 75% of the Warden phase",
		"    test   p50 0s, p90 900ms; 2 runs: 1 executed, 1 cached, predicted or skipped, 0 not reached; the gate failed in 1",
		"    lint   p50 100ms, p90 300ms; 2 runs: 2 executed, 0 cached, predicted or skipped, 0 not reached; the gate failed in 1",
		"  untrusted runs, apart (their gates report their own figures): 1 run",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}

	out, _, _ := capture(t, "status", "--stats", "--steps", "--window", "4h", "--json")
	var got struct {
		Steps struct {
			Runs       int
			FailedRuns int     `json:"gate_failed"`
			BatchShare float64 `json:"batch_share"`
			Steps      []struct {
				Step     string
				P50, P90 string
			}
		} `json:"steps"`
		Untrusted struct{ Runs int } `json:"untrusted_steps"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got.Steps.Runs != 2 || got.Steps.FailedRuns != 1 || got.Steps.BatchShare != 0.75 || len(got.Steps.Steps) != 2 ||
		got.Steps.Steps[0].Step != "test" || got.Steps.Steps[0].P90 != "900ms" || got.Untrusted.Runs != 1 {
		t.Errorf("%+v\n%s", got, out)
	}

	// Without --steps, nothing of it.
	if plain, _, _ := capture(t, "status", "--stats", "--window", "4h"); strings.Contains(plain, "step timings") {
		t.Errorf("--stats alone shows step timings:\n%s", plain)
	}
}

// #358: an advisory step is shown as advisory, never counted as executed or
// as a failure of its own.
func TestStatusStatsStepsShowsAnAdvisoryStep(t *testing.T) {
	repo := repoWith(t, "")
	ledger := store.NewFile(filepath.Join(repo.Dir, ".kiln", "state.json"))
	now := time.Now().UTC().Truncate(time.Second)
	d := int64(400)
	r := &run.Run{
		ID: "a", SHA: "a", Ref: "refs/heads/main", Repo: "o/r", Event: "push", Phase: run.PhaseSucceeded,
		StartedAt: now.Add(-20 * time.Minute), FinishedAt: now.Add(-10 * time.Minute),
		Timing: &run.Timing{Warden: "2s", StepsGate: "passed", Batches: []run.BatchTiming{{Index: 1, DurationMS: 500}},
			Steps: []run.StepTiming{{Step: "review", Batch: 1, Status: "advisory", Outcome: "advisory", DurationMS: &d}}},
	}
	if err := ledger.Save(r); err != nil {
		t.Fatal(err)
	}
	text, errOut, code := capture(t, "status", "--stats", "--steps", "--window", "4h")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	want := "1 runs: 0 executed, 0 cached, predicted or skipped, 0 not reached, 1 advisory (decides nothing); the gate failed in 0"
	if !strings.Contains(text, want) {
		t.Errorf("missing %q:\n%s", want, text)
	}
	out, _, _ := capture(t, "status", "--stats", "--steps", "--window", "4h", "--json")
	if !strings.Contains(out, `"advisory": 1`) && !strings.Contains(out, `"advisory":1`) {
		t.Errorf("the JSON does not count the advisory step:\n%s", out)
	}
}

// warden ADR 0019: a step that failed, errored or timed out is shown as
// failed, and one whose status or outcome kiln did not know as unknown,
// never as executed or skipped.
func TestStatusStatsStepsShowsFailedAndUnknownSteps(t *testing.T) {
	repo := repoWith(t, "")
	ledger := store.NewFile(filepath.Join(repo.Dir, ".kiln", "state.json"))
	now := time.Now().UTC().Truncate(time.Second)
	d := int64(400)
	for i, st := range [][2]string{{"timed_out", "executed"}, {"pass", "unknown"}} {
		r := &run.Run{
			ID: string(rune('a' + i)), SHA: string(rune('a' + i)), Ref: "refs/heads/main", Repo: "o/r", Event: "push",
			Phase: run.PhaseSucceeded, StartedAt: now.Add(-20 * time.Minute), FinishedAt: now.Add(-10 * time.Minute),
			Timing: &run.Timing{Warden: "2s", StepsGate: "passed", Batches: []run.BatchTiming{{Index: 1, DurationMS: 500}},
				Steps: []run.StepTiming{{Step: "slow", Batch: 1, Status: st[0], Outcome: st[1], DurationMS: &d}}},
		}
		if err := ledger.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	text, errOut, code := capture(t, "status", "--stats", "--steps", "--window", "4h")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	want := "2 runs: 1 executed, 0 cached, predicted or skipped, 0 not reached, 1 failed, " +
		"1 unknown (a status or outcome this kiln does not know); the gate failed in 0"
	if !strings.Contains(text, want) {
		t.Errorf("missing %q:\n%s", want, text)
	}
	out, _, _ := capture(t, "status", "--stats", "--steps", "--window", "4h", "--json")
	for _, field := range []string{"failed", "unknown"} {
		if !strings.Contains(out, `"`+field+`": 1`) && !strings.Contains(out, `"`+field+`":1`) {
			t.Errorf("the JSON does not count the %s step:\n%s", field, out)
		}
	}
}
