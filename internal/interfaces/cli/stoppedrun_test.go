package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// A kiln run stopped before its build starts (Ctrl-C while it reads its
// configuration, resolves the commit or takes its place in line) says that
// nothing was built and exits "not now", never 0, whatever the phase: a
// release that did not happen must not look done (#399).
func TestARunStoppedBeforeItsBuildNeverExitsZero(t *testing.T) {
	for _, event := range []string{"tag", "push"} {
		t.Run(event, func(t *testing.T) {
			repoWith(t, "")
			heldMachine(t)
			shortWaits(t, time.Minute)
			ctx, cancel := context.WithCancel(t.Context())
			cancel() // before Main: the first phase it reaches sees it

			ref := "refs/tags/v1.0.0"
			if event == "push" {
				ref = "refs/heads/main"
			}
			var out, errb bytes.Buffer
			code := Main(ctx, []string{"run", "--sha", "HEAD", "--event", event, "--ref", ref, "--quiet"},
				IO{Out: &out, Err: &errb})
			if code != ExitBusy {
				t.Errorf("exit %d, want %d:\n%s", code, ExitBusy, errb.String())
			}
			if !strings.Contains(errb.String(), "nothing was built") {
				t.Errorf("stderr does not say nothing was built:\n%s", errb.String())
			}
			if runs, err := store.NewFile(envconfig.DefaultDB).List(); err == nil && len(runs) > 0 {
				t.Errorf("a stopped run recorded %d run(s)", len(runs))
			}
		})
	}
}

// The rule for each phase a stop can hit, and what it leaves alone.
func TestWhatAStoppedRunSays(t *testing.T) {
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	slotStop := wrapExit(ExitBusy, errors.New("stopped while waiting for a build slot; nothing was built"))
	gateFailed := wrapExit(ExitFailed, errors.New("gate failed"))
	for name, c := range map[string]struct {
		ctx      context.Context
		err      error
		building bool
		code     int
		says     string
	}{
		"finished, then stopped":           {stopped, nil, true, ExitOK, ""},
		"an error, not stopped":            {context.Background(), gateFailed, true, ExitFailed, "gate failed"},
		"a config error, not stopped":      {context.Background(), wrapExit(ExitConfig, errors.New("not a git repository")), false, ExitConfig, "not a git repository"},
		"stopped in config (a killed git)": {stopped, wrapExit(ExitConfig, errors.New("not a git repository")), false, ExitBusy, "nothing was built"},
		"stopped, cancellation wrapped":    {stopped, fmt.Errorf("resolve: %w", context.Canceled), false, ExitBusy, "nothing was built"},
		"stopped in the slot wait":         {stopped, slotStop, false, ExitBusy, "waiting for a build slot"},
		"stopped while building":           {stopped, fmt.Errorf("task: %w", context.Canceled), true, ExitBusy, "did not finish"},
		"the build's own verdict":          {stopped, gateFailed, true, ExitFailed, "gate failed"},
	} {
		t.Run(name, func(t *testing.T) {
			var errb bytes.Buffer
			code := report(IO{Err: &errb}, stoppedRun(c.ctx, c.err, c.building))
			if code != c.code || !strings.Contains(errb.String(), c.says) {
				t.Errorf("exit %d (want %d), said %q (want %q)", code, c.code, errb.String(), c.says)
			}
		})
	}
}
