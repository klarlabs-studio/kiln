package prove

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// TestStepTimingsWithARealWarden runs a real gate through kiln's prover and
// checks that warden v0.49.0's timings document (warden.timings/v1) is
// asked for, passes kiln's checks, and names the gate's own steps (#192).
//
// Opt-in: KILN_TEST_WARDEN names a warden v0.49.0 or later. Unset, it skips.
func TestStepTimingsWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	repo := gittest.New(t)
	repo.Write(".warden.yaml", "hooks: { pre_push: true }\nsteps: { pre_push: [lint, vet] }\n"+
		"commands: { lint: \"true\", vet: \"true\" }\nrules: []\n")
	sha := repo.Commit("gate", "README.md", "x\n")

	phases := &ports.ProvePhases{}
	err := NewWarden(execx.NewSystem(), bin, "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: untrusted, Phases: phases,
	})
	if err != nil && !errors.Is(err, ports.ErrGatePassedUnpublished) {
		t.Fatalf("Prove: %v", err)
	}
	if phases.StepsDropped != "" {
		t.Fatalf("kiln dropped warden's own timings: %s", phases.StepsDropped)
	}
	names := map[string]string{}
	for _, s := range phases.Steps {
		names[s.Step] = s.Status
	}
	if names["lint"] != "pass" || names["vet"] != "pass" || !phases.StepsUntrusted || len(phases.Batches) == 0 ||
		phases.StepsGate != "passed" {
		t.Errorf("phases = %+v, want lint and vet passed, marked untrusted, with batches", phases)
	}
}

// TestTheClonesGitIsUnchangedAfterAnUntrustedGateWithARealWarden: a real
// warden gates a run without secrets, confined, and passes; the clone's
// .git is the same, byte for byte, afterwards (#345). warden makes its
// validation worktree in the run's own repository, which the confinement
// grants, never in the clone's .git, which it keeps read-only.
//
// Opt-in: KILN_TEST_WARDEN. Where a run without secrets gets no repository
// of its own (macOS, until ADR 0020 decides), it skips, saying so.
func TestTheClonesGitIsUnchangedAfterAnUntrustedGateWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	if !privateTree(untrusted) {
		t.Skip("a run without secrets gets no repository of its own on this platform")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	origin := gittest.New(t)
	origin.Write(".warden.yaml", "hooks: { pre_push: true }\nsteps: { pre_push: [lint] }\n"+
		"commands: { lint: \"true\" }\nrules: []\n")
	origin.Commit("base", "README.md", "base\n")
	clone := origin.Clone(t)
	head := clone.Commit("a fork's change", "README.md", "change\n")
	before := gitDirSnapshot(t, filepath.Join(clone.Dir, ".git"))

	err := NewWarden(execx.NewSystem(), bin, "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: clone.Dir, SHA: head, Policy: untrusted,
	})
	if err != nil && !errors.Is(err, ports.ErrGatePassedUnpublished) {
		t.Fatalf("Prove: %v", err)
	}
	after := gitDirSnapshot(t, filepath.Join(clone.Dir, ".git"))
	for path, entry := range after {
		if before[path] != entry {
			t.Errorf("the untrusted gate changed the clone's %s", path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			t.Errorf("the untrusted gate removed the clone's %s", path)
		}
	}
}
