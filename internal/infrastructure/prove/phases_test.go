package prove

import (
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// The gate's time is split into its phases (#192): checking the commit out
// into a worktree, carrying dependencies in, prove.setup, warden itself, and
// removing the worktree. Each is timed where it runs; a slow checkout is not
// a slow gate.
func TestProveTimesEachPhase(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")
	const wardenTakes, setupTakes = 300 * time.Millisecond, 150 * time.Millisecond

	fake := execx.NewFake()
	fake.On("warden run pre-push", execx.Response{Fn: func(execx.Cmd) (execx.Result, error) {
		time.Sleep(wardenTakes)
		return execx.Result{}, nil
	}})
	fake.On("sh -c", execx.Response{Fn: func(execx.Cmd) (execx.Result, error) {
		time.Sleep(setupTakes)
		return execx.Result{}, nil
	}})
	fake.On("git", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.NewSystem().Run(t.Context(), c)
	}})

	var phases ports.ProvePhases
	started := time.Now()
	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: trusted, Setup: "make deps", Phases: &phases,
	})
	took := time.Since(started)
	if err != nil {
		t.Fatalf("Prove: %v", err)
	}
	// Lower bounds only: a loaded machine makes any phase slower, never
	// faster. A phase charged to the wrong place leaves one short; one
	// counted twice makes the sum exceed the whole.
	if phases.Warden < wardenTakes || phases.Setup < setupTakes {
		t.Errorf("warden %s (want ≥ %s), setup %s (want ≥ %s)", phases.Warden, wardenTakes, phases.Setup, setupTakes)
	}
	if phases.Checkout <= 0 || phases.Cleanup <= 0 {
		t.Errorf("checkout %s, cleanup %s: want both timed", phases.Checkout, phases.Cleanup)
	}
	if sum := phases.Checkout + phases.Materialize + phases.Setup + phases.Warden + phases.Cleanup; sum > took {
		t.Errorf("phases add up to %s, more than the %s Prove took", sum, took)
	}
}

var errFake = errors.New("git failed")

// A checkout that fails is timed too, and nothing after it.
func TestAFailedCheckoutIsTimedAlone(t *testing.T) {
	fake := execx.NewFake().On("git", execx.Response{Err: errFake})
	var phases ports.ProvePhases
	if err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: t.TempDir(), SHA: "abc", Policy: trusted, Phases: &phases,
	}); err == nil {
		t.Fatal("Prove succeeded without a checkout")
	}
	if phases.Checkout <= 0 || phases.Warden != 0 || phases.Cleanup != 0 {
		t.Errorf("phases = %+v, want only the checkout", phases)
	}
}
