package prove

import (
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// The gate's peak memory is warden's, as the kernel accounted its wait
// (#192): prove.setup's is not in it, a failing gate keeps it, and a run
// without secrets is marked so the statistics keep it apart.
func TestProveRecordsTheGatesPeakMemory(t *testing.T) {
	const wardenPeak, setupPeak = 700 << 20, 900 << 20
	for name, c := range map[string]struct {
		policy    isolation.Policy
		fails     bool
		untrusted bool
	}{
		"a trusted gate that passes": {policy: trusted},
		"a trusted gate that fails":  {policy: trusted, fails: true},
		"an untrusted gate":          {policy: isolation.For(isolation.EventPullRequest, true), untrusted: true},
	} {
		t.Run(name, func(t *testing.T) {
			repo := gittest.New(t)
			sha := repo.Commit("first", "a.txt", "x\n")
			fake := execx.NewFake()
			fake.On("warden run pre-push", execx.Response{Fn: func(execx.Cmd) (execx.Result, error) {
				res := execx.Result{PeakRSS: wardenPeak}
				if c.fails {
					res.ExitCode = 1
					return res, &execx.ExitError{Cmd: "warden", Code: 1}
				}
				return res, nil
			}})
			fake.On("sh -c", execx.Response{Fn: func(execx.Cmd) (execx.Result, error) {
				return execx.Result{PeakRSS: setupPeak}, nil
			}})
			fake.On("git", execx.Response{Fn: func(cmd execx.Cmd) (execx.Result, error) {
				return execx.NewSystem().Run(t.Context(), cmd)
			}})

			var phases ports.ProvePhases
			err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: repo.Dir, SHA: sha, Policy: c.policy, Setup: "make deps", Phases: &phases,
			})
			if c.fails != errors.Is(err, ports.ErrGateFailed) {
				t.Fatalf("Prove: %v", err)
			}
			if phases.PeakRSS != wardenPeak || phases.PeakRSSUntrusted != c.untrusted {
				t.Errorf("peak %d, untrusted %v; want warden's %d, untrusted %v",
					phases.PeakRSS, phases.PeakRSSUntrusted, int64(wardenPeak), c.untrusted)
			}
		})
	}
}
