package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

func TestAFailureIsAttributedToItsCause(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want run.Cause
	}{
		{"the gate rejected the commit", ports.ErrGateFailed, run.CauseCommit},
		{"a task exited non-zero", fmt.Errorf("%w: build", ports.ErrTaskFailed), run.CauseCommit},
		{"the toolchain is missing", ports.ErrToolMissing, run.CauseEnvironment},
		{"another process held the lock", ports.ErrGateUnavailable, run.CauseEnvironment},
		// A warden killed by a signal reached no verdict (#332).
		{"warden was killed by a signal", fmt.Errorf("%w: warden: killed by signal 9 (killed)", ports.ErrGateKilled), run.CauseEnvironment},
		{"the host failed under the gate (#298)", fmt.Errorf("%w: %w", ports.ErrHostFailed, ports.ErrGateFailed), run.CauseEnvironment},
		{"the gate failed on an oversubscribed machine", fmt.Errorf("%w: %w", ports.ErrOversubscribed, ports.ErrGateFailed), run.CauseEnvironment},
		// A timeout wraps whatever the phase was doing when it ran out. A
		// hanging gate is about the machine, not the change.
		{"a phase timed out mid-gate", fmt.Errorf("%w: prove: %w", ErrPhaseTimeout, ports.ErrGateFailed), run.CauseEnvironment},
		// Anything kiln cannot place is assumed to be the box's problem, so it
		// keeps being retried rather than parked on a wrong verdict.
		{"an unrecognised failure", errors.New("registry: connection reset"), run.CauseEnvironment},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := causeOf(c.err); got != c.want {
				t.Errorf("causeOf(%v) = %q, want %q", c.err, got, c.want)
			}
		})
	}
}

func TestAFailedRunRecordsItsCauseAndInputs(t *testing.T) {
	h := newHarness(t)
	h.proveErr = ports.ErrGateFailed
	request := req(t, isolation.EventPush, false, "refs/heads/main")

	r, err := h.engine.Execute(t.Context(), request)
	if err == nil {
		t.Fatal("a rejected gate must fail the run")
	}

	if r.Cause != run.CauseCommit {
		t.Errorf("Cause = %q, want %q", r.Cause, run.CauseCommit)
	}
	if r.Inputs == "" || r.Inputs != h.engine.Inputs(request.Pipeline) {
		t.Errorf("Inputs = %q, want the engine's fingerprint %q", r.Inputs, h.engine.Inputs(request.Pipeline))
	}
}

func TestInputsChangeWithWhatCouldFixACommit(t *testing.T) {
	h := newHarness(t)
	p := pipeline(t)
	h.engine.KilnVersion = "v0.8.0"
	h.engine.ToolVersions = map[string]string{"warden": "1.0.0", "nox": "2.0.0"}
	base := h.engine.Inputs(p)

	if again := h.engine.Inputs(p); again != base {
		t.Fatalf("fingerprint is not stable: %q then %q", base, again)
	}

	upgradedKiln := *h.engine
	upgradedKiln.KilnVersion = "v0.9.0"
	upgradedTool := *h.engine
	upgradedTool.ToolVersions = map[string]string{"warden": "1.1.0", "nox": "2.0.0"}
	changedPipeline := pipeline(t)
	changedPipeline.Publish = nil

	for name, got := range map[string]string{
		"kiln upgraded":     upgradedKiln.Inputs(p),
		"warden upgraded":   upgradedTool.Inputs(p),
		"pipeline modified": h.engine.Inputs(changedPipeline),
	} {
		if got == base {
			t.Errorf("%s: fingerprint unchanged", name)
		}
	}
}

func TestACommitFailureWaitsForAChange(t *testing.T) {
	const ref = "refs/heads/main"
	s := store.NewMemory()
	failedAt := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	saveFailure(t, s, ref, run.CauseCommit, "inputs-a", failedAt)

	// Well past the hourly environment cap, and still not retried: nothing
	// that could change the outcome has changed.
	verdict, wait := Decide(s, sha, ref, failedAt.Add(3*time.Hour), "inputs-a")
	if verdict != Settled {
		t.Fatalf("verdict = %v, want Settled", verdict)
	}
	if wait <= 0 {
		t.Errorf("wait = %s, want time until the daily recheck", wait)
	}

	// A changed toolchain, kiln or pipeline is exactly what can turn a red
	// commit green, so it is tried at once.
	if verdict, _ := Decide(s, sha, ref, failedAt.Add(time.Minute), "inputs-b"); verdict != Build {
		t.Errorf("changed inputs: verdict = %v, want Build", verdict)
	}

	// The verdict "this is the commit's fault" can be wrong — a full disk
	// surfaces as a gate failure — so it is rechecked daily, never abandoned.
	if verdict, _ := Decide(s, sha, ref, failedAt.Add(SettledRetry+time.Minute), "inputs-a"); verdict != Build {
		t.Errorf("after a day: verdict = %v, want Build", verdict)
	}
}

func TestAnEnvironmentFailureKeepsTheBackoff(t *testing.T) {
	const ref = "refs/heads/main"
	for name, cause := range map[string]run.Cause{
		"environment":            run.CauseEnvironment,
		"ledger from older kiln": "",
	} {
		t.Run(name, func(t *testing.T) {
			s := store.NewMemory()
			failedAt := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
			saveFailure(t, s, ref, cause, "inputs-a", failedAt)

			if verdict, _ := Decide(s, sha, ref, failedAt.Add(5*time.Minute), "inputs-a"); verdict != Backoff {
				t.Errorf("verdict = %v, want Backoff", verdict)
			}
			if verdict, _ := Decide(s, sha, ref, failedAt.Add(RetryBase+time.Minute), "inputs-a"); verdict != Build {
				t.Errorf("verdict = %v, want Build after the first delay", verdict)
			}
		})
	}
}

func saveFailure(t *testing.T, s ports.Ledger, ref string, cause run.Cause, inputs string, at time.Time) {
	t.Helper()
	r := run.New(sha, ref, "push", false, "o/r")
	r.Fail(errors.New("failed"))
	r.Cause = cause
	r.Inputs = inputs
	r.StartedAt = at.Add(-time.Minute)
	r.FinishedAt = at
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
}

func saveInconclusive(t *testing.T, s ports.Ledger, sha string, gateDriven bool, at time.Time) {
	t.Helper()
	r := run.New(sha, inconclusiveRef, "pull_request", false, "o/r")
	r.Fail(fmt.Errorf("%w: %w", ports.ErrOversubscribed, ports.ErrGateFailed))
	r.Cause = run.CauseEnvironment
	r.Inputs = "inputs-a"
	r.Load = &run.Load{Start: 0.5, Peak: 7, GateDriven: gateDriven}
	if !gateDriven {
		r.Load.Start = 7
	}
	r.StartedAt = at.Add(-time.Minute)
	r.FinishedAt = at
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
}

// Only an unbroken run of gate-driven inconclusives under the current inputs
// stops the retries (#211). Anything else in between, or new inputs, means
// the next attempt may come out differently.
const inconclusiveRef = "refs/pull/62/head"

func TestOnlyConsecutiveGateDrivenInconclusivesStopTheRetries(t *testing.T) {
	const ref = inconclusiveRef
	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	later := t0.Add(12 * time.Hour)

	t.Run("at the bound", func(t *testing.T) {
		s := store.NewMemory()
		for i := range SelfOversubscribedLimit {
			saveInconclusive(t, s, sha, true, t0.Add(time.Duration(i)*time.Hour))
		}
		if verdict, _ := Decide(s, sha, ref, later, "inputs-a"); verdict != Stopped {
			t.Errorf("verdict = %v, want Stopped", verdict)
		}
	})
	t.Run("a day after the last run", func(t *testing.T) {
		s := store.NewMemory()
		for i := range SelfOversubscribedLimit {
			saveInconclusive(t, s, sha, true, t0.Add(time.Duration(i)*time.Hour))
		}
		last := t0.Add(time.Duration(SelfOversubscribedLimit-1) * time.Hour)
		if verdict, _ := Decide(s, sha, ref, last.Add(SettledRetry+time.Minute), "inputs-a"); verdict != Build {
			t.Errorf("verdict = %v, want Build: a misread load is rechecked daily", verdict)
		}
	})
	t.Run("one short of the bound", func(t *testing.T) {
		s := store.NewMemory()
		for i := range SelfOversubscribedLimit - 1 {
			saveInconclusive(t, s, sha, true, t0.Add(time.Duration(i)*time.Hour))
		}
		if verdict, _ := Decide(s, sha, ref, later, "inputs-a"); verdict != Build {
			t.Errorf("verdict = %v, want Build", verdict)
		}
	})
	t.Run("the latest load came from others", func(t *testing.T) {
		s := store.NewMemory()
		for i := range SelfOversubscribedLimit {
			saveInconclusive(t, s, sha, true, t0.Add(time.Duration(i)*time.Hour))
		}
		saveInconclusive(t, s, sha, false, t0.Add(10*time.Hour))
		if verdict, _ := Decide(s, sha, ref, later, "inputs-a"); verdict != Build {
			t.Errorf("verdict = %v, want Build", verdict)
		}
	})
	t.Run("the inputs changed", func(t *testing.T) {
		s := store.NewMemory()
		for i := range SelfOversubscribedLimit {
			saveInconclusive(t, s, sha, true, t0.Add(time.Duration(i)*time.Hour))
		}
		if verdict, _ := Decide(s, sha, ref, later, "inputs-b"); verdict != Build {
			t.Errorf("verdict = %v, want Build: a changed pipeline may have capped the gate", verdict)
		}
	})
	t.Run("another commit", func(t *testing.T) {
		s := store.NewMemory()
		for i := range SelfOversubscribedLimit {
			saveInconclusive(t, s, sha, true, t0.Add(time.Duration(i)*time.Hour))
		}
		other := "1111111111111111111111111111111111111111"
		saveInconclusive(t, s, other, true, t0.Add(10*time.Hour))
		if verdict, _ := Decide(s, other, ref, later, "inputs-a"); verdict != Build {
			t.Errorf("verdict = %v, want Build", verdict)
		}
	})
}

// #245: a run cancelled because its pull request head moved on says nothing
// about the commit. Should the head come back to it, it builds at once.
func TestASupersededRunIsNoFailureToBackOffFrom(t *testing.T) {
	const ref = "refs/pull/9/head"
	s := store.NewMemory()
	at := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	saveFailure(t, s, ref, run.CauseSuperseded, "inputs-a", at)
	if verdict, _ := Decide(s, sha, ref, at.Add(time.Minute), "inputs-a"); verdict != Build {
		t.Errorf("verdict = %v, want Build", verdict)
	}
}

// A gate the host failed under is retried on the box's backoff, not parked
// for a day as a commit that failed on its merits (#298): netrun #230 sat
// red for 24 hours behind a read-only Docker disk.
func TestAGateTheHostFailedIsRetriedSoon(t *testing.T) {
	const ref = "refs/heads/main"
	s := store.NewMemory()
	failedAt := time.Date(2026, 12, 20, 18, 34, 0, 0, time.UTC)
	cause := causeOf(fmt.Errorf("%w: %w", ports.ErrHostFailed, ports.ErrGateFailed))
	saveFailure(t, s, ref, cause, "inputs-b", failedAt)

	if verdict, _ := Decide(s, sha, ref, failedAt.Add(RetryBase+time.Minute), "inputs-b"); verdict != Build {
		t.Errorf("verdict %v %s after the failure, want Build: a host failure waits the box's backoff", verdict, RetryBase+time.Minute)
	}
}

// A failure for the box's reasons is retried on the hourly backoff, but not
// forever (#303 review): a host that stays broken, or a machine that stays
// loaded, would re-run the gate every hour for as long as the commit is
// open. After EnvironmentRetryLimit in a row under the same inputs the
// commit falls back to the daily retry; new inputs start the count again.
func TestABoxFailureThatKeepsComingBackIsRetriedDaily(t *testing.T) {
	const ref = "refs/heads/main"
	s := store.NewMemory()
	first := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	for i := range EnvironmentRetryLimit {
		saveFailure(t, s, ref, run.CauseEnvironment, "inputs-b", first.Add(time.Duration(i)*time.Hour))
	}
	last := first.Add(time.Duration(EnvironmentRetryLimit-1) * time.Hour)

	verdict, wait := Decide(s, sha, ref, last.Add(RetryCap+time.Minute), "inputs-b")
	if verdict != Exhausted || wait != SettledRetry-RetryCap-time.Minute {
		t.Errorf("Decide = %v in %s, want Exhausted in %s", verdict, wait, SettledRetry-RetryCap-time.Minute)
	}
	if verdict, _ := Decide(s, sha, ref, last.Add(SettledRetry+time.Minute), "inputs-b"); verdict != Build {
		t.Errorf("Decide a day later = %v, want Build", verdict)
	}
	if verdict, _ := Decide(s, sha, ref, last.Add(RetryCap+time.Minute), "inputs-c"); verdict != Build {
		t.Errorf("Decide under new inputs = %v, want Build on the hourly backoff", verdict)
	}
}

func TestABoxFailureBelowTheLimitKeepsTheHourlyRetry(t *testing.T) {
	const ref = "refs/heads/main"
	s := store.NewMemory()
	first := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	for i := range EnvironmentRetryLimit - 1 {
		saveFailure(t, s, ref, run.CauseEnvironment, "inputs-b", first.Add(time.Duration(i)*time.Hour))
	}
	// An earlier run the commit itself failed is not part of the streak.
	saveFailure(t, s, ref, run.CauseCommit, "inputs-b", first.Add(-time.Hour))
	last := first.Add(time.Duration(EnvironmentRetryLimit-2) * time.Hour)

	if verdict, _ := Decide(s, sha, ref, last.Add(RetryCap+time.Minute), "inputs-b"); verdict != Build {
		t.Errorf("Decide = %v after %d box failures, want Build", verdict, EnvironmentRetryLimit-1)
	}
}

// A warden killed every time (a gate that runs the machine out of memory,
// or a fork's gate that kills its own warden) is a box failure, run by run,
// and so falls back to the daily retry after EnvironmentRetryLimit in a row
// (#332): it never loops, and never counts as a pass or the commit's fault.
func TestAWardenKilledEveryTimeFallsBackToTheDailyRetry(t *testing.T) {
	h := newHarness(t)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		return fmt.Errorf("%w: warden: killed by signal 9 (killed)", ports.ErrGateKilled)
	})
	rq := req(t, isolation.EventPullRequest, true, "refs/pull/7/head")
	var last *run.Run
	for range EnvironmentRetryLimit {
		r, err := h.engine.Execute(t.Context(), rq)
		if err == nil || r.Phase != run.PhaseFailed || r.Cause != run.CauseEnvironment {
			t.Fatalf("run %+v, err %v: want a failed run, the box's cause", r, err)
		}
		last = r
	}
	verdict, _ := Decide(h.store, rq.SHA, rq.Ref, last.FinishedAt.Add(RetryCap+time.Minute), last.Inputs)
	if verdict != Exhausted {
		t.Errorf("Decide after %d killed wardens = %v, want Exhausted (the daily retry)", EnvironmentRetryLimit, verdict)
	}
}
