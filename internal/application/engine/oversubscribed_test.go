package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// fakeLoad is the machine's load per core, settable while a gate runs.
type fakeLoad struct {
	mu      sync.Mutex
	perCore float64
	err     error
}

func (f *fakeLoad) PerCore() (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.perCore, f.err
}

func (f *fakeLoad) set(v float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.perCore = v
}

// loadHarness is the ordinary harness with a load reading and a threshold of
// 3 per core, sampled fast enough for a test.
func loadHarness(t *testing.T, load *fakeLoad) *harness {
	t.Helper()
	h := newHarness(t)
	h.engine.Load = load
	h.engine.OversubscribedAt = 3
	h.engine.LoadSample = 5 * time.Millisecond
	return h
}

func proveTitle(h *harness) string {
	for i := len(h.checks.Events) - 1; i >= 0; i-- {
		if e := h.checks.Events[i]; e.Name == ports.NameProve && !e.Started {
			return e.Title
		}
	}
	return ""
}

// armada #251 failed its gate at load 69.8 on 10 cores and passed at load 3.
// A gate that fails on a machine that oversubscribed has not judged the
// commit: the failure is the box's, so it is retried on the environment
// backoff instead of settling against the commit for a day.
func TestAGateFailureOnAnOversubscribedMachineIsTheMachines(t *testing.T) {
	load := &fakeLoad{perCore: 7}
	h := loadHarness(t, load)
	h.proveErr = fmt.Errorf("%w: warden run pre-push --attest-only: exit 1", ports.ErrGateFailed)

	got, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/251/head"))

	if !errors.Is(err, ports.ErrOversubscribed) {
		t.Fatalf("err = %v, want ErrOversubscribed", err)
	}
	if got.Cause != run.CauseEnvironment {
		t.Errorf("Cause = %q, want %q: the commit was not judged", got.Cause, run.CauseEnvironment)
	}
	if !strings.Contains(err.Error(), "7.0") || !strings.Contains(err.Error(), "KILN_OVERSUBSCRIBED_LOAD") {
		t.Errorf("err should give the load and name the knob: %v", err)
	}
	// Still red: a commit whose gate result is inconclusive has not passed.
	if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionFailure {
		t.Errorf("prove check = %s, want failure", c)
	}
	if title := proveTitle(h); !strings.Contains(title, "inconclusive") {
		t.Errorf("prove check title = %q, want it to say the result is inconclusive", title)
	}
	verdict, wait := Decide(h.store, got.SHA, got.Ref, time.Now(), got.Inputs)
	if verdict != Backoff || wait > RetryBase {
		t.Errorf("Decide = %v after %s, want a retry within %s", verdict, wait, RetryBase)
	}
}

// The load average lags and the gate's own work raises it, so the reading at
// the start or the end can miss the spike. The peak while the gate ran counts.
func TestTheLoadIsSampledWhileTheGateRuns(t *testing.T) {
	load := &fakeLoad{perCore: 0.5}
	h := loadHarness(t, load)
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		load.set(6)
		time.Sleep(60 * time.Millisecond)
		load.set(0.5)
		return ports.ErrGateFailed
	})

	got, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))

	if !errors.Is(err, ports.ErrOversubscribed) || got.Cause != run.CauseEnvironment {
		t.Fatalf("err = %v, Cause = %q; a spike during the gate must count", err, got.Cause)
	}
}

// Everything else is unchanged: a rejection on a quiet machine, or with no
// reading to go on, is still the commit's; a pass under load is still a pass;
// and a gate that never ran keeps its own cause.
func TestOnlyAnOverloadedRejectionChangesItsCause(t *testing.T) {
	for _, tt := range []struct {
		name      string
		load      *fakeLoad
		threshold float64
		proveErr  error
		wantErr   error
		wantCause run.Cause
	}{
		{"a quiet machine", &fakeLoad{perCore: 1.2}, 3, ports.ErrGateFailed, ports.ErrGateFailed, run.CauseCommit},
		{"just under the threshold", &fakeLoad{perCore: 2.99}, 3, ports.ErrGateFailed, ports.ErrGateFailed, run.CauseCommit},
		{"an unreadable load", &fakeLoad{perCore: 9, err: errors.New("no loadavg")}, 3, ports.ErrGateFailed, ports.ErrGateFailed, run.CauseCommit},
		{"the check is off", &fakeLoad{perCore: 9}, 0, ports.ErrGateFailed, ports.ErrGateFailed, run.CauseCommit},
		{"no load probe", nil, 3, ports.ErrGateFailed, ports.ErrGateFailed, run.CauseCommit},
		{"a pass under load", &fakeLoad{perCore: 9}, 3, nil, nil, ""},
		{"a missing toolchain under load", &fakeLoad{perCore: 9}, 3, ports.ErrToolMissing, ports.ErrToolMissing, run.CauseEnvironment},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			if tt.load != nil {
				h.engine.Load = tt.load
			}
			h.engine.OversubscribedAt = tt.threshold
			h.engine.LoadSample = 5 * time.Millisecond
			h.proveErr = tt.proveErr

			got, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))

			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) || errors.Is(err, ports.ErrOversubscribed) {
				t.Errorf("err = %v, want %v and not ErrOversubscribed", err, tt.wantErr)
			}
			if got.Cause != tt.wantCause {
				t.Errorf("Cause = %q, want %q", got.Cause, tt.wantCause)
			}
		})
	}
}

// gateDrivesTheLoad is a gate that takes a quiet machine past the threshold
// by itself and fails, the way lexora's unbounded `go test -race ./...`
// did on 2026-12-15: 20 inconclusive runs in 7 hours (#211).
func gateDrivesTheLoad(h *harness, load *fakeLoad) {
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		h.proved++
		load.set(7)
		time.Sleep(30 * time.Millisecond)
		load.set(0.5)
		return fmt.Errorf("%w: warden run pre-push --attest-only: exit 1", ports.ErrGateFailed)
	})
}

// A gate that drives the load past the threshold by itself recreates that
// load on every retry. After SelfOversubscribedLimit such runs of one commit
// under the same inputs, kiln stops retrying it on its own and says why and
// what fixes it, instead of looping. It never becomes a pass.
func TestAGateThatOversubscribesTheMachineByItselfStopsBeingRetried(t *testing.T) {
	load := &fakeLoad{perCore: 0.5}
	h := loadHarness(t, load)
	gateDrivesTheLoad(h, load)
	request := req(t, isolation.EventPullRequest, false, "refs/pull/62/head")

	for i := 1; i < SelfOversubscribedLimit; i++ {
		got, err := h.engine.Execute(t.Context(), request)
		if !errors.Is(err, ports.ErrOversubscribed) || errors.Is(err, ports.ErrSelfOversubscribed) {
			t.Fatalf("run %d: err = %v, want an ordinary inconclusive below the bound", i, err)
		}
		if got.Load == nil || !got.Load.GateDriven || got.Load.Start != 0.5 || got.Load.Peak != 7 {
			t.Fatalf("run %d: Load = %+v, want the quiet start and the peak recorded as gate-driven", i, got.Load)
		}
		if verdict, _ := Decide(h.store, got.SHA, got.Ref, time.Now(), got.Inputs); verdict != Backoff {
			t.Fatalf("run %d: Decide = %v, want Backoff below the bound", i, verdict)
		}
	}

	got, err := h.engine.Execute(t.Context(), request)

	if !errors.Is(err, ports.ErrSelfOversubscribed) || !errors.Is(err, ports.ErrOversubscribed) {
		t.Fatalf("err = %v, want ErrSelfOversubscribed at the bound", err)
	}
	if got.Phase != run.PhaseFailed || got.Cause != run.CauseEnvironment {
		t.Errorf("Phase = %q, Cause = %q: still a failed run the commit is not blamed for", got.Phase, got.Cause)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionFailure {
		t.Errorf("prove check = %s, want failure: an inconclusive is never a pass", c)
	}
	if title := proveTitle(h); !strings.Contains(title, "by itself") {
		t.Errorf("prove check title = %q, want it to name the gate as the cause", title)
	}
	if !strings.Contains(err.Error(), "parallelism") || !strings.Contains(err.Error(), "kiln run") {
		t.Errorf("err should name the fix and the hand retry: %v", err)
	}
	for _, later := range []time.Duration{0, RetryCap, SettledRetry, 7 * SettledRetry} {
		if verdict, _ := Decide(h.store, got.SHA, got.Ref, time.Now().Add(later), got.Inputs); verdict != Stopped {
			t.Errorf("Decide after %s = %v, want Stopped", later, verdict)
		}
	}

	// The owner's retry still runs the gate: `kiln run` does not ask Decide.
	before := h.proved
	if _, err := h.engine.Execute(t.Context(), request); !errors.Is(err, ports.ErrSelfOversubscribed) {
		t.Errorf("hand retry: err = %v", err)
	}
	if h.proved != before+1 {
		t.Errorf("hand retry ran the gate %d times, want once", h.proved-before)
	}
}

// Load that was already there when the gate started is someone else's, so a
// retry on a quieter machine is the right answer however often it happens.
func TestAGateFailingOnAMachineBusyWithOthersKeepsBeingRetried(t *testing.T) {
	load := &fakeLoad{perCore: 7}
	h := loadHarness(t, load)
	h.proveErr = ports.ErrGateFailed
	request := req(t, isolation.EventPullRequest, false, "refs/pull/251/head")

	for i := range SelfOversubscribedLimit + 2 {
		got, err := h.engine.Execute(t.Context(), request)
		if !errors.Is(err, ports.ErrOversubscribed) || errors.Is(err, ports.ErrSelfOversubscribed) {
			t.Fatalf("run %d: err = %v, want an ordinary inconclusive", i+1, err)
		}
		if got.Load == nil || got.Load.GateDriven {
			t.Fatalf("run %d: Load = %+v, want it recorded as not gate-driven", i+1, got.Load)
		}
		if verdict, _ := Decide(h.store, got.SHA, got.Ref, time.Now().Add(RetryCap+time.Minute), got.Inputs); verdict != Build {
			t.Fatalf("run %d: Decide = %v, want Build after the backoff", i+1, verdict)
		}
	}
}

// The count is per commit: a new push is a new gate, and may be the one that
// capped its parallelism.
func TestANewCommitStartsTheCountAgain(t *testing.T) {
	load := &fakeLoad{perCore: 0.5}
	h := loadHarness(t, load)
	gateDrivesTheLoad(h, load)
	request := req(t, isolation.EventPullRequest, false, "refs/pull/62/head")
	for range SelfOversubscribedLimit {
		_, _ = h.engine.Execute(t.Context(), request)
	}

	request.SHA = "1111111111111111111111111111111111111111"
	got, err := h.engine.Execute(t.Context(), request)

	if errors.Is(err, ports.ErrSelfOversubscribed) {
		t.Fatalf("err = %v: a new commit's first inconclusive is not past the bound", err)
	}
	if verdict, _ := Decide(h.store, got.SHA, got.Ref, time.Now().Add(RetryCap+time.Minute), got.Inputs); verdict != Build {
		t.Errorf("Decide for the new commit = %v, want Build", verdict)
	}
}
