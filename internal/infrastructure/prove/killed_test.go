//go:build unix

package prove

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// selfKillingWarden is a warden that a signal ends mid-gate, as the
// out-of-memory killer or jetsam would, or a gate's own step killing its
// parent. It answers the timings probe as an older warden does.
func selfKillingWarden(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "warden")
	script := "#!/bin/sh\n" +
		"if [ \"$2\" = pre-commit ]; then echo 'warden: unknown argument \"--timings-json\"' >&2; exit 2; fi\n" +
		"kill -9 $$\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	return bin
}

// A warden killed by a signal kiln did not send reached no verdict (#332):
// never a pass, never a failed gate. A trusted run and an untrusted one
// alike: a fork's gate can kill its own warden, and gains nothing by it.
func TestAWardenKilledByASignalReachedNoVerdict(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")
	for name, policy := range map[string]isolation.Policy{
		"trusted": trusted, "untrusted": isolation.For(isolation.EventPullRequest, true),
	} {
		t.Run(name, func(t *testing.T) {
			err := NewWarden(execx.NewSystem(), selfKillingWarden(t), "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: repo.Dir, SHA: sha, Policy: policy, Phases: &ports.ProvePhases{},
			})
			if err == nil {
				t.Fatal("a killed warden passed the gate")
			}
			if !errors.Is(err, ports.ErrGateKilled) {
				t.Errorf("err = %v, want ErrGateKilled", err)
			}
			if errors.Is(err, ports.ErrGateFailed) {
				t.Errorf("a killed warden reads as a failed gate: %v", err)
			}
			if !strings.Contains(err.Error(), "killed by signal 9") {
				t.Errorf("the error does not name the signal: %v", err)
			}
		})
	}
}

// The step statistics count a killed warden's run as inconclusive.
func TestAKilledWardensGateVerdictIsInconclusive(t *testing.T) {
	if got := gateVerdictOf(&execx.ExitError{Cmd: "warden", Code: -1, Signal: 9}); got != "inconclusive" {
		t.Errorf("gateVerdictOf(killed) = %q, want inconclusive", got)
	}
	if got := gateVerdictOf(&execx.ExitError{Cmd: "warden", Code: 1}); got != "failed" {
		t.Errorf("gateVerdictOf(exit 1) = %q, want failed", got)
	}
}
