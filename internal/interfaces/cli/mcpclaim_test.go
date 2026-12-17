package cli

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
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
	// The remote a claim is checked against (#220): the repository itself,
	// so main's commit is the remote's tip, named as the operator names it.
	t.Setenv("KILN_REMOTE_URL", repo.Dir)
	t.Setenv("KILN_MCP_ALLOW_RUN", "1")

	deps, err := boot.Build(t.Context(), boot.Options{Dir: repo.Dir})
	if err != nil {
		t.Fatal(err)
	}
	proved := 0
	deps.Engine.Prover = ports.ProveFunc(func(_ context.Context, r ports.ProveRequest) error {
		proved++
		// warden's note, which the remote (the repository itself) then holds.
		repo.Git("notes", "--ref=warden", "add", "-f", "-m", "the gate's note", r.SHA)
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

// #220 on the MCP surface: an untrusted run rewrote the clone's
// refs/remotes/origin/main and refs/heads/main to its own commit. The claim
// is checked against the remote, so the commit is still not a push.
func TestMCPPushClaimsIgnoreRefsRewrittenInTheClone(t *testing.T) {
	upstream := repoWith(t, "")
	tip := upstream.Head()
	box := upstream.Clone(t)
	t.Setenv("KILN_REMOTE_URL", upstream.Dir) // the remote the operator names (#220)
	t.Chdir(box.Dir)
	planted := box.Commit("planted by a pull request's gate", "evil.txt", "x\n")
	box.Git("update-ref", "refs/remotes/origin/main", planted)
	box.Git("update-ref", "refs/heads/main", planted)
	t.Setenv("KILN_MCP_ALLOW_RUN", "1")

	deps, err := boot.Build(t.Context(), boot.Options{Dir: box.Dir})
	if err != nil {
		t.Fatal(err)
	}
	proved := 0
	deps.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		proved++
		return nil
	})
	f := &facade{deps: deps}
	if _, err := f.Run(t.Context(), mcpsrv.RunRequest{SHA: planted, Event: isolation.EventPush}); err == nil {
		t.Error("the planted commit was granted as a push")
	}
	if proved != 0 {
		t.Fatalf("the gate ran %d times for a refused claim", proved)
	}
	if _, err := deps.CheckClaim(t.Context(), isolation.EventPush, "", tip); err != nil {
		t.Errorf("the remote's tip was refused: %v", err)
	}
}

// moveAfterAsk is the remote's runner with a gate beside it: right after the
// claim's ask, move runs once.
type moveAfterAsk struct {
	execx.Runner
	once sync.Once
	move func()
}

func (m *moveAfterAsk) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	res, err := m.Runner.Run(ctx, c)
	if slices.Contains(c.Args, "ls-remote") {
		m.once.Do(m.move)
	}
	return res, err
}

// #220 review B2 on the MCP surface: kiln_run with sha "main" was checked for
// the commit main named then, and built whatever main named a moment later.
func TestMCPBuildsTheCommitItsClaimWasCheckedFor(t *testing.T) {
	upstream := repoWith(t, "")
	tip := upstream.Head()
	box := upstream.Clone(t)
	t.Setenv("KILN_REMOTE_URL", upstream.Dir) // the remote the operator names (#220)
	t.Chdir(box.Dir)
	t.Setenv("KILN_MCP_ALLOW_RUN", "1")
	deps, err := boot.Build(t.Context(), boot.Options{Dir: box.Dir})
	if err != nil {
		t.Fatal(err)
	}
	planted := strings.TrimSpace(box.Git("commit-tree", tip+"^{tree}", "-p", tip, "-m", "planted by a gate"))
	deps.Remote.Runner = &moveAfterAsk{Runner: deps.Remote.Runner, move: func() {
		box.Git("update-ref", "refs/heads/main", planted)
	}}
	var built []string
	deps.Engine.Prover = ports.ProveFunc(func(_ context.Context, r ports.ProveRequest) error {
		built = append(built, r.SHA)
		return nil
	})
	f := &facade{deps: deps}
	_, _ = f.Run(t.Context(), mcpsrv.RunRequest{SHA: "main", Event: isolation.EventPush})
	if len(built) != 1 || built[0] != tip {
		t.Errorf("built %v, want only %s, the commit the claim was checked for (planted: %s)", built, tip, planted)
	}
}
