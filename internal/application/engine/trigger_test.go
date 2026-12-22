package engine

import (
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// Every run records why it ran, apart from how it ended (#192, and the
// owner's note on it): the first attempt, a retry after whose failure, a
// change of inputs, a head that came back, or a run by hand. The values are
// the ledger's: written out here, so a placeholder cannot pass.
func TestEveryRunRecordsWhyItRan(t *testing.T) {
	const ref = "refs/heads/main"
	prior := func(h *harness, phase run.Phase, cause run.Cause, inputs string) {
		r := run.New(sha, ref, "push", false, "klarlabs-studio/kiln")
		r.Phase, r.Cause, r.Inputs = phase, cause, inputs
		r.StartedAt = time.Now().Add(-48 * time.Hour)
		r.FinishedAt = r.StartedAt.Add(time.Minute)
		if phase == run.PhaseFailed {
			r.Error = errors.New("earlier").Error()
		}
		if err := h.store.Save(r); err != nil {
			panic(err)
		}
	}
	for name, c := range map[string]struct {
		setup   func(h *harness, inputs string)
		byHand  bool
		want    string
		attempt int
	}{
		"the first attempt": {func(*harness, string) {}, false, "first", 1},
		"after the commit's own failure": {func(h *harness, in string) {
			prior(h, run.PhaseFailed, run.CauseCommit, in)
		}, false, "retry_commit", 2},
		"after the inputs changed": {func(h *harness, _ string) {
			prior(h, run.PhaseFailed, run.CauseCommit, "other-inputs")
		}, false, "inputs_changed", 2},
		"after the box failed": {func(h *harness, in string) {
			prior(h, run.PhaseFailed, run.CauseEnvironment, in)
			prior(h, run.PhaseFailed, run.CauseEnvironment, in)
		}, false, "retry_environment", 3},
		"after the proof was not published": {func(h *harness, in string) {
			prior(h, run.PhaseFailed, run.CauseProvenance, in)
		}, false, "retry_provenance", 2},
		"a head that came back": {func(h *harness, in string) {
			prior(h, run.PhaseFailed, run.CauseSuperseded, in)
		}, false, "after_superseded", 2},
		"after an older run without a cause": {func(h *harness, in string) {
			prior(h, run.PhaseFailed, "", in)
		}, false, "retry", 2},
		"again after a success": {func(h *harness, in string) {
			prior(h, run.PhaseSucceeded, "", in)
		}, false, "again", 2},
		"by hand, whatever came before": {func(h *harness, in string) {
			prior(h, run.PhaseFailed, run.CauseCommit, in)
		}, true, "by_hand", 2},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			rq := req(t, isolation.EventPush, false, ref)
			rq.ByHand = c.byHand
			c.setup(h, h.engine.Inputs(rq.Pipeline))
			r, _ := h.engine.Execute(t.Context(), rq)
			if string(r.Trigger) != c.want || r.Attempt != c.attempt {
				t.Errorf("trigger %q, attempt %d; want %q, %d", r.Trigger, r.Attempt, c.want, c.attempt)
			}
		})
	}
}

// Posting the prove check's result is timed apart from the note's
// publication (#192): a slow status API is not a slow gate.
func TestTheProveStatusPostIsTimed(t *testing.T) {
	h := newHarness(t)
	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if r.Timing == nil || r.Timing.Status == "" {
		t.Fatalf("timing = %+v, want the status post's duration", r.Timing)
	}
	if _, err := time.ParseDuration(r.Timing.Status); err != nil {
		t.Errorf("status = %q, not a duration: %v", r.Timing.Status, err)
	}
}

// A scheduled task run says so (#192, #196).
func TestAScheduledRunRecordsItsTrigger(t *testing.T) {
	h := newHarness(t)
	h.engine.Worktrees = inPlace{}
	h.engine.Tasks = &recordingTasks{}
	rq := req(t, isolation.EventPush, false, "refs/heads/main")
	rq.Dir = t.TempDir()
	r, err := h.engine.RunScheduled(t.Context(), rq, []config.NamedTask{{Name: "nightly", Task: config.Task{Run: "true"}}})
	if err != nil {
		t.Fatalf("RunScheduled: %v", err)
	}
	if string(r.Trigger) != "scheduled" {
		t.Errorf("trigger %q, want \"scheduled\"", r.Trigger)
	}
}
