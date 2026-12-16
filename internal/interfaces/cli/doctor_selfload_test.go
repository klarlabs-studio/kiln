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

func saveSelfLoaded(t *testing.T, s ports.Ledger, sha, ref string, gateDriven bool, at time.Time) *run.Run {
	t.Helper()
	r := run.New(sha, ref, "pull_request", false, "o/r")
	r.Fail(fmt.Errorf("%w: %w", ports.ErrOversubscribed, ports.ErrGateFailed))
	r.Cause = run.CauseEnvironment
	r.Inputs = "inputs-a"
	r.Load = &run.Load{Start: 0.5, Peak: 8.7, GateShare: 0.9, GateDriven: gateDriven}
	if !gateDriven {
		r.Load.GateShare = 0.1
	}
	r.StartedAt, r.FinishedAt = at.Add(-time.Minute), at
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
	return r
}

// #211: a ref whose current head the watch loop holds back because its gate
// oversubscribes the machine by itself is a doctor warning that names the
// fix. A head still being retried, an older head, a ref the loop stopped
// seeing, and a commit whose inputs have changed since are not.
func TestDoctorWarnsAboutAGateThatOversubscribesTheMachineByItself(t *testing.T) {
	const (
		stopped  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		retried  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		oldHead  = "cccccccccccccccccccccccccccccccccccccccc"
		newHead  = "dddddddddddddddddddddddddddddddddddddddd"
		closedPR = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	)
	s := store.NewMemory()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	t0 := now.Add(-4 * time.Hour)
	for i := range engine.SelfOversubscribedLimit {
		at := t0.Add(time.Duration(i) * time.Hour)
		saveSelfLoaded(t, s, stopped, "refs/pull/62/head", true, at)
		saveSelfLoaded(t, s, retried, "refs/pull/63/head", i != engine.SelfOversubscribedLimit-1, at)
		saveSelfLoaded(t, s, oldHead, "refs/pull/64/head", true, at)
		saveSelfLoaded(t, s, closedPR, "refs/pull/65/head", true, at.Add(-3*24*time.Hour))
	}
	saveSelfLoaded(t, s, newHead, "refs/pull/64/head", false, now.Add(-time.Minute))

	r := &doctorReport{}
	r.checkGateLoad(s, "inputs-a", now)

	out := r.String()
	for _, want := range []string{"warn", "by itself", run.ShortSHA(stopped), "8.7", "90%", "parallelism", "kiln run --ref refs/pull/62/head"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output lacks %q:\n%s", want, out)
		}
	}
	for _, sha := range []string{retried, oldHead, newHead, closedPR} {
		if strings.Contains(out, run.ShortSHA(sha)) {
			t.Errorf("%s is not held back but was reported:\n%s", run.ShortSHA(sha), out)
		}
	}
	if r.fatal {
		t.Error("a held-back commit is a warning: the box itself works")
	}

	r = &doctorReport{}
	r.checkGateLoad(s, "inputs-b", now)
	if strings.Contains(r.String(), "by itself") {
		t.Errorf("new inputs are gated again, so nothing is held back:\n%s", r.String())
	}
}

// A share kiln could not read is shown as unknown, not as 0%.
func TestStatusSaysAnUnreadShareIsUnknown(t *testing.T) {
	r := saveSelfLoaded(t, store.NewMemory(), "cccccccccccccccccccccccccccccccccccccccc", "refs/pull/62/head", false, time.Now())
	r.Load.GateShare = 0
	var out bytes.Buffer
	printStatus(IO{Out: &out, Err: &out}, r)
	if !strings.Contains(out.String(), "share of the CPU unknown") || strings.Contains(out.String(), "0%") {
		t.Errorf("status should say the share is unknown:\n%s", out.String())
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
		r := saveSelfLoaded(t, store.NewMemory(), "cccccccccccccccccccccccccccccccccccccccc", "refs/pull/62/head", tt.gateDriven, time.Now())
		var out bytes.Buffer
		printStatus(IO{Out: &out, Err: &out}, r)
		if !strings.Contains(out.String(), "peaked at 8.7") || !strings.Contains(out.String(), tt.want) {
			t.Errorf("status lacks the load or %q:\n%s", tt.want, out.String())
		}
	}
}
