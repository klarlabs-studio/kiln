package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// statusConfig is a commit's warden status setting, scripted.
type statusConfig struct {
	context string
	on      bool
	err     error
	asked   int
}

func (c *statusConfig) WardenStatusContext(context.Context, string, string) (string, bool, error) {
	c.asked++
	return c.context, c.on, c.err
}

// forgeStatuses is the forge's answer for one commit's status, scripted:
// state, found and err every time, or then, in order, from the second read.
type forgeStatuses struct {
	state   string
	found   bool
	err     error
	then    []forgeAnswer
	asked   int
	context string
	sha     string
}

type forgeAnswer struct {
	state string
	found bool
	err   error
}

func (f *forgeStatuses) CommitStatus(_ context.Context, sha, statusContext string) (string, bool, error) {
	f.asked++
	f.sha, f.context = sha, statusContext
	if f.asked > 1 && len(f.then) >= f.asked-1 {
		a := f.then[f.asked-2]
		return a.state, a.found, a.err
	}
	return f.state, f.found, f.err
}

// withStatuses is a box whose gates publish their notes, whose commits turn
// warden's status on under cfg, and whose forge answers with forge.
func withStatuses(t *testing.T, cfg *statusConfig, forge *forgeStatuses) *harness {
	t.Helper()
	h := withNotes(newHarness(t), &remoteNotes{published: true})
	h.engine.StatusConfig = cfg
	if forge != nil {
		h.engine.Statuses = forge
	}
	// The wait before a second read is recorded, never slept.
	h.engine.statusWait = func(context.Context, time.Duration) error { return nil }
	return h
}

// #343, warden ADR 0015 §1: after a passing gate in a repository with
// status on, kiln reads warden/gate from the forge and records what it
// shows. A read that fails is unknown, never missing; a pending status
// (warden's partial gate) is not missing either. None of it changes the
// run's verdict: it succeeds, publishes, and its check passes, whatever
// the forge shows.
func TestAPassingGateRecordsWhatTheForgeShowsForItsStatus(t *testing.T) {
	for name, c := range map[string]struct {
		forge forgeStatuses
		want  run.GateStatus
	}{
		"success":         {forgeStatuses{state: "success", found: true}, run.GateStatusSuccess},
		"missing":         {forgeStatuses{then: []forgeAnswer{{}}}, run.GateStatusMissing},
		"pending":         {forgeStatuses{state: "pending", found: true}, run.GateStatusPending},
		"failure":         {forgeStatuses{state: "failure", found: true}, run.GateStatusFailure},
		"error":           {forgeStatuses{state: "error", found: true}, run.GateStatusError},
		"read failed":     {forgeStatuses{err: errors.New("github: 403 Resource not accessible")}, run.GateStatusUnknown},
		"read failed too": {forgeStatuses{found: false, err: errors.New("github: rate limited")}, run.GateStatusUnknown},
		"an odd state":    {forgeStatuses{state: "neutral", found: true}, run.GateStatusUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			forge := c.forge
			h := withStatuses(t, &statusConfig{context: "warden/gate", on: true}, &forge)

			r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))

			if err != nil || r.Phase != run.PhaseSucceeded || r.Cause != "" || h.published != 1 {
				t.Fatalf("err = %v, phase = %s, cause = %q, published = %d: the status must not change the verdict",
					err, r.Phase, r.Cause, h.published)
			}
			if c, ok := h.checks.Conclusions(ports.NameProve); !ok || c != ports.ConclusionSuccess {
				t.Errorf("prove check = %s (completed %v), want success whatever the status", c, ok)
			}
			if r.GateStatus != c.want {
				t.Errorf("gate status = %q, want %q", r.GateStatus, c.want)
			}
			if forge.asked < 1 || forge.sha != sha || forge.context != "warden/gate" {
				t.Errorf("asked the forge %d times, for %q under %q", forge.asked, forge.sha, forge.context)
			}
			stored, _ := h.store.Get(r.ID)
			if stored == nil || stored.GateStatus != c.want {
				t.Errorf("the ledger holds %+v, want the gate status recorded", stored)
			}
		})
	}
}

func TestTheStatusIsLookedForUnderTheCommitsOwnContext(t *testing.T) {
	forge := &forgeStatuses{state: "success", found: true}
	h := withStatuses(t, &statusConfig{context: "gate / warden", on: true}, forge)

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if forge.context != "gate / warden" {
		t.Errorf("looked under %q, want the configured context", forge.context)
	}
}

// Nothing is looked for, or recorded, where warden posts no status: the
// count is of repositories that turned it on.
func TestNoStatusIsLookedForWhereItIsNotOn(t *testing.T) {
	forge := &forgeStatuses{}
	h := withStatuses(t, &statusConfig{context: "warden/gate", on: false}, forge)

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	if forge.asked != 0 || r.GateStatus != "" {
		t.Errorf("asked %d times, recorded %q: the status is not on", forge.asked, r.GateStatus)
	}
}

// Not knowing whether the status is on, or having no forge to ask, is
// unknown: never missing, and never a reason to fail.
func TestAStatusKilnCannotLookForIsUnknown(t *testing.T) {
	t.Run("the config could not be read", func(t *testing.T) {
		forge := &forgeStatuses{}
		h := withStatuses(t, &statusConfig{err: errors.New("object is not what its id says")}, forge)
		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
		if err != nil || r.Phase != run.PhaseSucceeded {
			t.Fatalf("err = %v, phase = %s", err, r.Phase)
		}
		if r.GateStatus != run.GateStatusUnknown || forge.asked != 0 {
			t.Errorf("gate status = %q, forge asked %d times; want unknown, not asked", r.GateStatus, forge.asked)
		}
	})
	t.Run("no forge", func(t *testing.T) {
		h := withStatuses(t, &statusConfig{context: "warden/gate", on: true}, nil)
		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
		if err != nil || r.Phase != run.PhaseSucceeded {
			t.Fatalf("err = %v, phase = %s", err, r.Phase)
		}
		if r.GateStatus != run.GateStatusUnknown {
			t.Errorf("gate status = %q, want unknown", r.GateStatus)
		}
	})
}

// Only a gate that ran and passed posts a status: a skip, a fork's gate and
// a failed gate are not looked at, so they never count as missing.
func TestOnlyAGateThatRanAndPassedIsLookedAt(t *testing.T) {
	t.Run("a trusted skip", func(t *testing.T) {
		forge := &forgeStatuses{}
		h := withStatuses(t, &statusConfig{context: "warden/gate", on: true}, forge)
		h.engine.Notes = &remoteNotes{published: true, gates: 1}
		h.engine.Republisher = h.engine.Notes.(*remoteNotes)
		h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
		if err != nil || !r.Skipped {
			t.Fatalf("err = %v, skipped = %v", err, r.Skipped)
		}
		if forge.asked != 0 || r.GateStatus != "" {
			t.Errorf("asked %d times, recorded %q for a skip", forge.asked, r.GateStatus)
		}
	})
	t.Run("a fork", func(t *testing.T) {
		forge := &forgeStatuses{}
		h := withStatuses(t, &statusConfig{context: "warden/gate", on: true}, forge)
		r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/9/head"))
		if err != nil {
			t.Fatal(err)
		}
		if forge.asked != 0 || r.GateStatus != "" {
			t.Errorf("asked %d times, recorded %q for a fork", forge.asked, r.GateStatus)
		}
	})
	t.Run("a failed gate", func(t *testing.T) {
		forge := &forgeStatuses{}
		h := withStatuses(t, &statusConfig{context: "warden/gate", on: true}, forge)
		h.proveErr = errors.New("warden: 2 checks failed")
		r, _ := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
		if forge.asked != 0 || r.GateStatus != "" {
			t.Errorf("asked %d times, recorded %q for a failed gate", forge.asked, r.GateStatus)
		}
	})
}

// #344 review: the forge is read right after warden posted, and a status
// can take a moment to show. Nothing on the first read is read once more,
// after a short wait inside the same limit, before it counts as missing:
// a slow read must not inflate the count.
func TestNothingOnTheFirstReadIsReadOnceMore(t *testing.T) {
	for name, c := range map[string]struct {
		then  []forgeAnswer
		want  run.GateStatus
		reads int
	}{
		"missing, then success": {[]forgeAnswer{{state: "success", found: true}}, run.GateStatusSuccess, 2},
		"missing twice":         {[]forgeAnswer{{}}, run.GateStatusMissing, 2},
		"missing, then an error": {[]forgeAnswer{{err: errors.New("github: 502 Bad Gateway")}},
			run.GateStatusUnknown, 2},
	} {
		t.Run(name, func(t *testing.T) {
			forge := &forgeStatuses{then: c.then}
			h := withStatuses(t, &statusConfig{context: "warden/gate", on: true}, forge)
			var waited []time.Duration
			h.engine.statusWait = func(_ context.Context, d time.Duration) error {
				waited = append(waited, d)
				return nil
			}
			r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
			if err != nil || r.Phase != run.PhaseSucceeded {
				t.Fatalf("err = %v, phase = %s", err, r.Phase)
			}
			if r.GateStatus != c.want || forge.asked != c.reads {
				t.Errorf("gate status = %q after %d reads, want %q after %d", r.GateStatus, forge.asked, c.want, c.reads)
			}
			if len(waited) != 1 || waited[0] <= 0 || waited[0] >= gateStatusTimeout {
				t.Errorf("waited %v before the second read, want one wait inside the %s limit", waited, gateStatusTimeout)
			}
		})
	}
}

// Only nothing is read again: an answer is recorded as it is, and a read
// that failed is unknown at once.
func TestAnAnswerIsNotReadAgain(t *testing.T) {
	for name, forge := range map[string]*forgeStatuses{
		"success": {state: "success", found: true},
		"pending": {state: "pending", found: true},
		"error":   {err: errors.New("github: rate limited")},
	} {
		t.Run(name, func(t *testing.T) {
			h := withStatuses(t, &statusConfig{context: "warden/gate", on: true}, forge)
			waits := 0
			h.engine.statusWait = func(context.Context, time.Duration) error { waits++; return nil }
			if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
				t.Fatal(err)
			}
			if forge.asked != 1 || waits != 0 {
				t.Errorf("read %d times, waited %d times; want one read, no wait", forge.asked, waits)
			}
		})
	}
}

// A wait the limit or a cancellation cuts short never reads as missing:
// the second read did not happen, so kiln does not know.
func TestAWaitCutShortIsUnknown(t *testing.T) {
	forge := &forgeStatuses{then: []forgeAnswer{{}}}
	h := withStatuses(t, &statusConfig{context: "warden/gate", on: true}, forge)
	h.engine.statusWait = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil || r.Phase != run.PhaseSucceeded {
		t.Fatalf("err = %v, phase = %s", err, r.Phase)
	}
	if r.GateStatus != run.GateStatusUnknown || forge.asked != 1 {
		t.Errorf("gate status = %q after %d reads, want unknown after 1", r.GateStatus, forge.asked)
	}
}
