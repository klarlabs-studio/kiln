package cli

import (
	"context"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/interfaces/mcpsrv"
)

// KILN_MCP_ALLOW_RUN lets an agent ask for push and tag runs. It does not let
// the agent say which commit is a push: that is checked against the clone,
// exactly as kilnd checks POST /v1/run. Otherwise an agent could have any
// commit the clone holds built, signed and published with the box's
// credentials (H3, through the MCP surface).
func TestMCPPushClaimsAreCheckedAgainstTheClone(t *testing.T) {
	repo := repoWith(t, "")
	main := repo.Head()
	repo.Git("checkout", "-q", "--detach")
	stranger := repo.Commit("stranger", "evil.txt", "x\n")
	repo.Git("update-ref", "refs/kiln/pull/7", stranger)
	repo.Git("checkout", "-q", "main")
	t.Setenv("KILN_MCP_ALLOW_RUN", "1")

	deps, err := boot.Build(t.Context(), boot.Options{Dir: repo.Dir})
	if err != nil {
		t.Fatal(err)
	}
	proved := 0
	deps.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		proved++
		return nil
	})
	f := &facade{deps: deps}

	if _, err := f.Run(t.Context(), mcpsrv.RunRequest{
		SHA: stranger, Event: isolation.EventPush, Ref: "refs/heads/main",
	}); err == nil {
		t.Error("a push claim for a commit off main was granted")
	}
	if _, err := f.Run(t.Context(), mcpsrv.RunRequest{SHA: stranger, Event: isolation.EventTag}); err == nil {
		t.Error("a tag claim with no tag was granted")
	}
	if proved != 0 {
		t.Fatalf("the gate ran %d times for refused claims", proved)
	}

	if _, err := f.Run(t.Context(), mcpsrv.RunRequest{SHA: main, Event: isolation.EventPush}); err != nil {
		t.Errorf("a push of main's own commit was refused: %v", err)
	}
	if proved != 1 {
		t.Errorf("the gate ran %d times, want 1 for the granted claim", proved)
	}
}
