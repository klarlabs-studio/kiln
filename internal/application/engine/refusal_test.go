package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// refusals records what the engine told about a refusal.
type refusals struct {
	told    []string
	kinds   []string
	mayRun  int
	err     error
	ctxErrs []error
}

func (f *refusals) Refused(ctx context.Context, sha string, r ports.Refusal) error {
	f.told = append(f.told, sha)
	f.kinds = append(f.kinds, r.Kind)
	f.ctxErrs = append(f.ctxErrs, ctx.Err())
	return f.err
}

func (f *refusals) MayRun() error { f.mayRun++; return nil }

// #351: a trusted run its tool guard refuses says so on its commit, with
// the general refusal and never the guard's message; the run still fails
// with the guard's own error.
func TestARefusedTrustedRunSaysSoOnItsCommit(t *testing.T) {
	h := newHarness(t)
	h.engine.ToolGuard = &tools{verifyErr: errPlanted}
	told := &refusals{}
	h.engine.Refusals = told

	rq := req(t, isolation.EventPush, false, "refs/heads/main")
	_, err := h.engine.Execute(t.Context(), rq)
	if !errors.Is(err, ports.ErrToolTampered) {
		t.Fatalf("Execute = %v, want the guard's refusal", err)
	}
	if len(told.told) != 1 || told.told[0] != rq.SHA || told.kinds[0] != ports.RefusalTools.Kind {
		t.Fatalf("told %v %v, want %s once, as tools", told.told, told.kinds, rq.SHA)
	}
	if told.mayRun != 0 {
		t.Error("a refused run ended the refusal")
	}
}

// Told on a context that outlives the run's: a run cancelled as it was
// refused still says so.
func TestARefusalIsToldOnAContextThatOutlivesTheRun(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.engine.ToolGuard = &cancellingVerify{cancel: cancel}
	told := &refusals{}
	h.engine.Refusals = told
	_, _ = h.engine.Execute(ctx, req(t, isolation.EventPush, false, "refs/heads/main"))
	if len(told.ctxErrs) != 1 || told.ctxErrs[0] != nil {
		t.Errorf("told %d times, on contexts that said %v; want once, not cancelled", len(told.ctxErrs), told.ctxErrs)
	}
}

// cancellingVerify cancels the run as its tool guard refuses it.
type cancellingVerify struct {
	tools
	cancel context.CancelFunc
}

func (g *cancellingVerify) Verify(context.Context) error {
	g.cancel()
	return errPlanted
}

// A refusal the forge does not take is logged; the run fails on the
// guard's error, not the forge's.
func TestAFailedTellingDoesNotChangeTheRunsError(t *testing.T) {
	h := newHarness(t)
	h.engine.ToolGuard = &tools{verifyErr: errPlanted}
	h.engine.Refusals = &refusals{err: errors.New("github is down")}
	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if !errors.Is(err, ports.ErrToolTampered) {
		t.Errorf("Execute = %v, want the guard's refusal", err)
	}
}

// A trusted run its guards let start ends a refusal on record. An
// untrusted run says nothing about it either way: it runs whatever the
// trusted side's guards would say.
func TestARunTheGuardsLetStartEndsTheRefusal(t *testing.T) {
	h := newHarness(t)
	h.engine.ToolGuard = &tools{}
	told := &refusals{}
	h.engine.Refusals = told
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if told.mayRun != 1 || len(told.told) != 0 {
		t.Errorf("mayRun %d, told %v; want the refusal ended once and nothing told", told.mayRun, told.told)
	}
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head")); err != nil {
		t.Fatal(err)
	}
	if told.mayRun != 1 {
		t.Errorf("an untrusted run ended the refusal")
	}
}

// Errors that are not a guard's refusal tell nothing.
func TestOnlyAGuardsRefusalIsTold(t *testing.T) {
	h := newHarness(t)
	h.engine.ToolGuard = &tools{verifyErr: fmt.Errorf("toolguard: read the records: %w", errors.New("permission denied"))}
	told := &refusals{}
	h.engine.Refusals = told
	_, _ = h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if len(told.told) != 0 {
		t.Errorf("told %v for an error that is no refusal", told.told)
	}
}

// #354 second review, point 2: a trusted rerun of a commit the box already
// built, refused, does not tell it: its green check stays green, since the
// box does not build it again after the acknowledgement.
func TestARefusedRerunOfABuiltCommitTellsNothing(t *testing.T) {
	h := newHarness(t)
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatalf("first run: %v", err)
	}
	h.engine.ToolGuard = &tools{verifyErr: errPlanted}
	told := &refusals{}
	h.engine.Refusals = told
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); !errors.Is(err, ports.ErrToolTampered) {
		t.Fatalf("rerun = %v, want the guard's refusal", err)
	}
	if len(told.told) != 0 {
		t.Errorf("told %v about a commit the box already built", told.told)
	}
}

// #354 second review, point 1: a run whose event the pipeline does not
// route to prove proves nothing, so its refusal tells nothing.
func TestARefusedRunWithoutProveTellsNothing(t *testing.T) {
	h := newHarness(t)
	h.engine.ToolGuard = &tools{verifyErr: errPlanted}
	told := &refusals{}
	h.engine.Refusals = told
	rq := req(t, isolation.EventPush, false, "refs/heads/main")
	rq.Pipeline.On.Push = nil
	_, _ = h.engine.Execute(t.Context(), rq)
	if len(told.told) != 0 {
		t.Errorf("told %v for an event without prove", told.told)
	}
}

// failingLedger is a ledger whose runs cannot be listed.
type failingLedger struct{ ports.Ledger }

func (failingLedger) List() ([]*run.Run, error) {
	return nil, errors.New("state.json: unexpected end of JSON input")
}

// #354 second review, point 3: a ledger that cannot be read tells nothing.
func TestAnUnreadableLedgerTellsNothing(t *testing.T) {
	if waits, err := AwaitsTheBox(failingLedger{}, sha, "refs/heads/main"); err == nil || waits {
		t.Errorf("AwaitsTheBox = %v, %v; want an error, never a commit that waits", waits, err)
	}
}
