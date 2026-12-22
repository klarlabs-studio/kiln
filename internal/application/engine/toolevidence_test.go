package engine

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// The tool guard's record says which run it watched and how that run ended,
// so a refusal later can be told apart from a run that was never observed to
// its end (#179). The outcome is a fixed label, never the gate's output.
func TestTheToolWatchIsToldTheRunAndHowItEnded(t *testing.T) {
	for name, c := range map[string]struct {
		proveErr error
		cancel   bool
		want     ports.RunOutcome
	}{
		"a gate that passed":     {nil, false, ports.OutcomeSucceeded},
		"a gate that failed":     {errors.New("lint: 3 findings"), false, ports.OutcomeFailed},
		"an oversubscribed gate": {ports.ErrOversubscribed, false, ports.OutcomeOversubscribed},
		"a host that failed":     {ports.ErrHostFailed, false, ports.OutcomeHostFailed},
		"a run cancelled midway": {nil, true, ports.OutcomeCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.proveErr = c.proveErr
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			g := &tools{}
			if c.cancel {
				g.cancelOnWatch = stop
			}
			h.engine.ToolGuard = g

			r, _ := h.engine.Execute(ctx, req(t, isolation.EventPullRequest, true, "refs/pull/1/head"))
			if g.finished != 1 {
				t.Fatalf("finished %d times, want once", g.finished)
			}
			if len(g.runIDs) != 1 || g.runIDs[0] == "" || g.runIDs[0] != r.ID {
				t.Errorf("the watch was given run %q, want this run's id %q", g.runIDs, r.ID)
			}
			if g.outcome != c.want {
				t.Errorf("outcome = %q, want %q", g.outcome, c.want)
			}
		})
	}
}
