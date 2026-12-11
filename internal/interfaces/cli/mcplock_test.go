package cli

import (
	"context"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
	"go.klarlabs.de/kiln/internal/interfaces/mcpsrv"
)

// mcpFacade is the MCP surface over a fresh repository, with a gate that
// counts the times it ran.
func mcpFacade(t *testing.T) (*facade, *int) {
	t.Helper()
	repo := repoWith(t, "")
	deps, err := boot.Build(t.Context(), boot.Options{Dir: repo.Dir})
	if err != nil {
		t.Fatal(err)
	}
	proved := 0
	deps.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		proved++
		return nil
	})
	return &facade{deps: deps}, &proved
}

// An agent's kiln_run is a build like kiln run's, on the same checkout: it
// takes the repository lock, and is refused while another build holds it,
// instead of racing that build's worktrees and ledger writes (audit M9).
func TestMCPRunTakesTheRepositoryLock(t *testing.T) {
	f, proved := mcpFacade(t)
	held, err := lock.TryAcquire(lock.PathFor(f.deps.Dir), "kiln watch --once")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()

	_, err = f.Run(t.Context(), mcpsrv.RunRequest{SHA: "HEAD", Event: isolation.EventPullRequest, PR: 0})
	if err == nil || !strings.Contains(err.Error(), "kiln watch --once") {
		t.Errorf("err = %v, want a refusal naming the holder", err)
	}
	if *proved != 0 {
		t.Error("the gate ran while another build held the repository")
	}
}

// And it takes a build slot, so the machine-wide limit holds for agents too.
func TestMCPRunWaitsForABuildSlot(t *testing.T) {
	fullMachine(t)
	f, proved := mcpFacade(t)

	_, err := f.Run(t.Context(), mcpsrv.RunRequest{SHA: "HEAD", Event: isolation.EventPullRequest})
	if err == nil || !strings.Contains(err.Error(), "build slot") {
		t.Errorf("err = %v, want a full machine", err)
	}
	if *proved != 0 {
		t.Error("the gate ran on a full machine")
	}
}
