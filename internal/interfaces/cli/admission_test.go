package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// Every watch path holds a gate for the machine's load as the operator set
// it: a box that ignored KILN_ADMIT_LOAD would start gates the operator asked
// it to hold.
func TestTheWatcherAdmitsBuildsByTheConfiguredLoad(t *testing.T) {
	repo := t.TempDir()
	deps := &boot.Deps{
		Dir:   repo,
		Store: store.NewFile(filepath.Join(repo, ".kiln", "runs.json")),
		Log:   obs.Discard(),
		Env:   envconfig.Env{AdmitLoad: 1.5, AdmitWait: 3 * time.Minute},
	}

	w := newWatcher(deps, false)
	gate := w.Admission
	if gate.Load == nil {
		t.Fatal("watcher has no load probe; admission can never hold a build")
	}
	if gate.Below != 1.5 || gate.LoadWait != 3*time.Minute {
		t.Errorf("admission %v for %s, want 1.5 for 3m", gate.Below, gate.LoadWait)
	}
	// Without the queue a box waiting for the load has no turn to keep, and
	// any box polling at the right moment takes the slot ahead of it.
	if gate.Queue == nil || gate.Slots == nil {
		t.Error("watcher admits without the machine's queue and slots")
	}
}

// `kiln run` waits on the same admission path as a box's tick: the machine's
// load as the operator set it, not only a slot. A run started by hand on a
// loaded machine would otherwise fail on deadlines that have nothing to do
// with the commit (ADR 0003), and take the slot from a box waiting in line.
func TestARunOnALoadedMachineIsBusyNotFailed(t *testing.T) {
	repoWith(t, "")
	t.Setenv("KILN_ADMIT_LOAD", "2")
	t.Setenv("KILN_ADMIT_WAIT", "0s")
	saved := machineLoad
	machineLoad = fixedLoad(9)
	t.Cleanup(func() { machineLoad = saved })

	out, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--quiet")

	if code != ExitBusy {
		t.Errorf("code = %d, want %d\n%s%s", code, ExitBusy, out, errOut)
	}
	if !strings.Contains(errOut, "machine load") {
		t.Errorf("stderr should say the machine is loaded: %q", errOut)
	}
}

type fixedLoad float64

func (l fixedLoad) PerCore() (float64, error) { return float64(l), nil }

// #412: a box with KILN_RERUN_RED=idle holds red reruns, asking the same
// queue admission waits in; unset, it doesn't.
func TestTheWatcherHoldsRedRerunsByTheBoxsSetting(t *testing.T) {
	for value, idle := range map[string]bool{"": false, "idle": true} {
		repo := t.TempDir()
		deps := &boot.Deps{
			Dir:   repo,
			Store: store.NewFile(filepath.Join(repo, ".kiln", "runs.json")),
			Log:   obs.Discard(),
			Env:   envconfig.Env{RerunRed: value},
		}
		w := newWatcher(deps, false)
		if w.RerunRedWhenIdle != idle || w.Line == nil {
			t.Errorf("%q: holds = %v, line = %v", value, w.RerunRedWhenIdle, w.Line)
		}
	}
}
