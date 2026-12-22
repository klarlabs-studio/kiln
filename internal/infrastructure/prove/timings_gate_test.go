package prove

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// newUsage is what warden v0.49.0 prints for `run pre-commit --timings-json`
// with no path: it parses its arguments before doing anything else.
const newUsage = "warden: --timings-json needs a file path; usage: warden run <pre-commit|pre-push> [--attest-only] " +
	"[--timings-json PATH] [--proof-key tree --runner ID] [--merge-result REMOTE/BASE]"

// timedGate is a fake warden v0.49.0 that writes body (if any) where kiln
// asks, and exits with code. It records each gate's command.
func timedGate(body string, code int, gates *[]execx.Cmd) *execx.Fake {
	return fakeRepo().
		On("warden run pre-commit --timings-json", execx.Response{ExitCode: 2, Stderr: newUsage}).
		On("warden run pre-push --attest-only", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
			*gates = append(*gates, c)
			if i := slices.Index(c.Args, "--timings-json"); i >= 0 && body != "" {
				if err := os.WriteFile(c.Args[i+1], []byte(body), 0o600); err != nil {
					return execx.Result{}, err
				}
			}
			if code != 0 {
				return execx.Result{ExitCode: code, Stderr: "lint failed"}, &execx.ExitError{Cmd: "warden", Code: code, Stderr: "lint failed"}
			}
			return execx.Result{}, nil
		}})
}

func proveTimed(t *testing.T, fake *execx.Fake, untrustedRun bool) (*ports.ProvePhases, error) {
	t.Helper()
	policy := trusted
	if untrustedRun {
		policy = untrusted
	}
	phases := &ports.ProvePhases{}
	err := NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: policy, Phases: phases,
	})
	return phases, err
}

// A warden that takes --timings-json is asked for it, and its steps reach
// the run's phases (#192).
func TestAGateRecordsWardensStepTimings(t *testing.T) {
	var gates []execx.Cmd
	phases, err := proveTimed(t, timedGate(doc(okSteps, `{"index":1,"duration_ms":0}`), 0, &gates), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(gates) != 1 || !slices.Contains(gates[0].Args, "--timings-json") {
		t.Fatalf("gates = %v, want one asking for timings", gates)
	}
	if len(phases.Steps) != 3 || phases.Steps[0].Step != "lint" || phases.StepsUntrusted || phases.StepsDropped != "" {
		t.Errorf("phases = %+v", phases)
	}
}

// An older warden is never given the flag, and records nothing.
func TestAnOlderWardenIsNotAskedForTimings(t *testing.T) {
	var gates []execx.Cmd
	fake := fakeRepo().
		On("warden run pre-commit --timings-json", execx.Response{ExitCode: 2,
			Stderr: `warden: unknown argument "--timings-json"; usage: warden run <pre-commit|pre-push> [--attest-only]`}).
		On("warden run pre-push --attest-only", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
			gates = append(gates, c)
			return execx.Result{}, nil
		}})
	phases, err := proveTimed(t, fake, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(gates) != 1 || slices.Contains(gates[0].Args, "--timings-json") || len(phases.Steps) != 0 {
		t.Errorf("gates %v, phases %+v: want no flag and no steps", gates, phases)
	}
}

// An untrusted run's gate may write its timings file and nothing more: one
// directory of its own, new for each run (#192 review). Its steps are marked
// as the untrusted run's.
func TestAnUntrustedRunWritesItsOwnTimingsDirectoryOnly(t *testing.T) {
	var gates []execx.Cmd
	fake := timedGate(doc(okSteps, `{"index":1,"duration_ms":0}`), 0, &gates)
	var dirs []string
	for range 2 {
		phases, err := proveTimed(t, fake, true)
		if err != nil {
			t.Fatal(err)
		}
		if !phases.StepsUntrusted || len(phases.Steps) != 3 {
			t.Errorf("phases = %+v, want the steps, marked untrusted", phases)
		}
	}
	for _, g := range gates {
		i := slices.Index(g.Args, "--timings-json")
		if i < 0 || g.Confine == nil {
			t.Fatalf("an untrusted gate ran without timings or confinement: %v", g)
		}
		dir := strings.TrimSuffix(g.Args[i+1], "/timings.json")
		if !slices.Contains(g.Confine.Writable, dir) {
			t.Errorf("the timings directory %s is not writable to the confined gate: %v", dir, g.Confine.Writable)
		}
		// The throwaway warden key's directory, and the timings', nothing else.
		if len(g.Confine.Writable) != 2 {
			t.Errorf("writable = %v, want the key's and the timings' directories only", g.Confine.Writable)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("the timings directory %s outlived the run", dir)
		}
		dirs = append(dirs, dir)
	}
	if len(dirs) != 2 || dirs[0] == dirs[1] {
		t.Errorf("timings directories %v, want one per run", dirs)
	}
}

// Timings missing or dropped never change a run's result (#192 review): a
// passing gate passes, a failing one fails the same way, and a failing
// gate's timings, the useful ones, are kept.
func TestTimingsNeverChangeTheGatesResult(t *testing.T) {
	for name, c := range map[string]struct {
		body    string
		code    int
		steps   bool
		dropped bool
	}{
		"pass, good timings":    {doc(okSteps, `{"index":1,"duration_ms":0}`), 0, true, false},
		"pass, no timings":      {"", 0, false, true},
		"pass, hostile timings": {"\x1b]0;x\x07", 0, false, true},
		"fail, good timings":    {doc(okSteps, `{"index":1,"duration_ms":0}`), 1, true, false},
		"fail, no timings":      {"", 1, false, true},
		"fail, hostile timings": {"\x1b]0;x\x07", 1, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			var gates []execx.Cmd
			phases, err := proveTimed(t, timedGate(c.body, c.code, &gates), false)
			if c.code == 0 && err != nil {
				t.Errorf("a passing gate failed: %v", err)
			}
			if c.code != 0 && !errors.Is(err, ports.ErrGateFailed) {
				t.Errorf("a failing gate returned %v, want ErrGateFailed", err)
			}
			if got := len(phases.Steps) > 0; got != c.steps {
				t.Errorf("steps recorded %v, want %v: %+v", got, c.steps, phases)
			}
			if got := phases.StepsDropped != ""; got != c.dropped {
				t.Errorf("dropped %q, want a reason: %v", phases.StepsDropped, c.dropped)
			}
			// The gate's own verdict, from warden's exit, never from the
			// document (#331 review).
			want := "passed"
			if c.code != 0 {
				want = "failed"
			}
			if phases.StepsGate != want {
				t.Errorf("gate verdict %q, want %q", phases.StepsGate, want)
			}
		})
	}
}

// A gate that ends without a verdict (a held lock, a missing tool, a
// cancelled run) is inconclusive: neither passed nor failed (#331 review).
func TestAnInconclusiveGatesTimingsAreMarkedSo(t *testing.T) {
	for name, code := range map[string]int{"lock held (75)": 75, "tool missing (78)": 78, "unpublished note (4)": 4} {
		t.Run(name, func(t *testing.T) {
			var gates []execx.Cmd
			phases, _ := proveTimed(t, timedGate(doc(okSteps, `{"index":1,"duration_ms":0}`), code, &gates), false)
			want := "inconclusive"
			if code == 4 {
				want = "passed" // the gate passed; only its note was not published
			}
			if phases.StepsGate != want {
				t.Errorf("gate verdict %q, want %q", phases.StepsGate, want)
			}
		})
	}
}

// Only an answer warden gave is kept (#331 review): a probe that could not
// start, or ran out of time, is asked again on the next run, so one bad
// moment does not turn timings off for the life of the process.
func TestAProbeWithoutAnAnswerIsAskedAgain(t *testing.T) {
	answers := []execx.Response{
		{Err: errors.New("fork/exec warden: resource temporarily unavailable")},
		{ExitCode: 2, Stderr: newUsage},
	}
	probes := 0
	var gates []execx.Cmd
	fake := fakeRepo().
		On("warden run pre-commit --timings-json", execx.Response{Fn: func(execx.Cmd) (execx.Result, error) {
			a := answers[min(probes, len(answers)-1)]
			probes++
			if a.Err != nil {
				return execx.Result{}, a.Err
			}
			return execx.Result{ExitCode: a.ExitCode, Stderr: a.Stderr}, &execx.ExitError{Cmd: "warden", Code: a.ExitCode, Stderr: a.Stderr}
		}}).
		On("warden run pre-push --attest-only", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
			gates = append(gates, c)
			return execx.Result{}, nil
		}})
	w := NewWarden(fake, "warden", "nox")
	for range 3 {
		if err := w.Prove(t.Context(), ports.ProveRequest{RepoDir: "/repo", SHA: "abc123", Policy: trusted,
			Phases: &ports.ProvePhases{}}); err != nil {
			t.Fatal(err)
		}
	}
	if probes != 2 {
		t.Errorf("probed %d times, want twice: again after no answer, then never after warden's", probes)
	}
	if len(gates) != 3 || slices.Contains(gates[0].Args, "--timings-json") || !slices.Contains(gates[1].Args, "--timings-json") ||
		!slices.Contains(gates[2].Args, "--timings-json") {
		t.Errorf("gates %v: want timings asked from the second run on", gates)
	}
}
