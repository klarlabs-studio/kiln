package cli

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

func saveSelfLoaded(t *testing.T, s ports.Ledger, sha string, gateDriven bool, at time.Time) *run.Run {
	t.Helper()
	r := run.New(sha, "refs/pull/62/head", "pull_request", false, "o/r")
	r.Fail(fmt.Errorf("%w: %w", ports.ErrOversubscribed, ports.ErrGateFailed))
	r.Cause = run.CauseEnvironment
	r.Inputs = "inputs-a"
	r.Load = &run.Load{Start: 0.5, Peak: 8.7, GateDriven: gateDriven}
	r.StartedAt, r.FinishedAt = at.Add(-time.Minute), at
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
	return r
}

// #211: a commit the watch loop stopped retrying because its gate
// oversubscribes the machine by itself is a doctor warning that names the
// fix. One that is still being retried is not.
func TestDoctorWarnsAboutAGateThatOversubscribesTheMachineByItself(t *testing.T) {
	const stopped = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const retried = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	s := store.NewMemory()
	t0 := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	for i := range engine.SelfOversubscribedLimit {
		saveSelfLoaded(t, s, stopped, true, t0.Add(time.Duration(i)*time.Hour))
		saveSelfLoaded(t, s, retried, i != engine.SelfOversubscribedLimit-1, t0.Add(time.Duration(i)*time.Hour))
	}

	r := &doctorReport{}
	r.checkGateLoad(s)

	out := r.String()
	for _, want := range []string{"warn", "by itself", run.ShortSHA(stopped), "8.7", "parallelism", "kiln run --ref refs/pull/62/head"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, run.ShortSHA(retried)) {
		t.Errorf("a commit still being retried was reported as stopped:\n%s", out)
	}
	if r.fatal {
		t.Error("a stopped commit is a warning: the box itself works")
	}
}

// `kiln status` shows the load around an inconclusive gate and whose it
// likely was, so an operator can tell the machine from the gate.
func TestStatusShowsTheLoadAroundAnInconclusiveGate(t *testing.T) {
	for _, tt := range []struct {
		gateDriven bool
		want       string
	}{
		{true, "the gate's own parallelism"},
		{false, "other work on the machine"},
	} {
		r := saveSelfLoaded(t, store.NewMemory(), "cccccccccccccccccccccccccccccccccccccccc", tt.gateDriven, time.Now())
		var out bytes.Buffer
		printStatus(IO{Out: &out, Err: &out}, r)
		if !strings.Contains(out.String(), "peaked at 8.7") || !strings.Contains(out.String(), tt.want) {
			t.Errorf("status lacks the load or %q:\n%s", tt.want, out.String())
		}
	}
}
