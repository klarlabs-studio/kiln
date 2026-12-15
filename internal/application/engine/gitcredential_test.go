package engine

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// A trusted gate pushes its note with the box's token (#193). An App token
// lasts an hour, so it is renewed before each gate rather than once per
// process, and it is renewed before the prover starts, not after.
func TestATrustedGateRenewsTheGitCredentialFirst(t *testing.T) {
	h := newHarness(t)
	var order []string
	h.engine.GitCredential = func(context.Context) error { order = append(order, "credential"); return nil }
	h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		order = append(order, "prove")
		return nil
	})

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != "credential" || order[1] != "prove" {
		t.Errorf("order = %v", order)
	}
}

// A fork's gate gets no credential, so there is nothing to renew for it.
func TestAForkGateDoesNotAskForTheGitCredential(t *testing.T) {
	h := newHarness(t)
	asked := 0
	h.engine.GitCredential = func(context.Context) error { asked++; return nil }

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/7/head")); err != nil {
		t.Fatal(err)
	}
	if asked != 0 {
		t.Errorf("asked %d times for a fork", asked)
	}
}

// A credential that cannot be renewed does not stop the gate: the gate's
// verdict still matters, and the note's publication is confirmed on the
// remote afterwards, which is where a push that failed for it shows.
func TestAGitCredentialFailureStillRunsTheGate(t *testing.T) {
	h := newHarness(t)
	h.engine.GitCredential = func(context.Context) error { return errors.New("app: 401") }

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if h.proved != 1 {
		t.Errorf("proved = %d", h.proved)
	}
}
