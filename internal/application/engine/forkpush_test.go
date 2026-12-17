package engine

import (
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// Review of #240, S1: isolation.For grants a push or a tag secrets, publish
// and the provenance skip whatever fork says, while the engine turned off its
// exact-note confirmation for any fork. A push or tag claimed as a fork
// (kilnd POST /v1/run with "fork": true, MCP kiln_run, kiln run --fork)
// skipped the gate on a ref-only verify and published with the box's
// secrets. "Untrusted head" and "push or tag" contradict each other: the run
// is refused before anything runs.
func TestAPushOrTagClaimedAsAForkIsRefused(t *testing.T) {
	for _, tc := range []struct {
		event isolation.Event
		ref   string
	}{
		{isolation.EventPush, "refs/heads/main"},
		{isolation.EventTag, "refs/tags/v1.0.0"},
	} {
		t.Run(tc.event.String(), func(t *testing.T) {
			h := newHarness(t)
			r, err := h.engine.Execute(t.Context(), req(t, tc.event, true, tc.ref))
			if err == nil || r.Phase == run.PhaseSucceeded {
				t.Fatalf("a %s claimed as a fork ran: err = %v", tc.event, err)
			}
			if h.proved != 0 || h.published != 0 {
				t.Errorf("proved %d, published %d: want nothing", h.proved, h.published)
			}

			if _, err := h.engine.Republish(t.Context(), req(t, tc.event, true, tc.ref)); !errors.Is(err, ErrNotRepublishable) {
				t.Errorf("Republish of a %s claimed as a fork: err = %v", tc.event, err)
			}
		})
	}
}
