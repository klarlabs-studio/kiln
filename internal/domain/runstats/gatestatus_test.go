package runstats

import (
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// #343, warden ADR 0015 §1: the count is of passing gates whose status
// was looked for, by what the forge showed, over the attempts that
// finished in the window. A run it was not looked for on is not counted.
func TestTheGatesStatusIsCounted(t *testing.T) {
	from := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	at := func(h int, status run.GateStatus) *run.Run {
		return &run.Run{
			Repo: "acme/app", Ref: "refs/heads/main", SHA: "c" + time.Duration(h).String(), Phase: run.PhaseSucceeded,
			StartedAt: from.Add(time.Duration(h) * time.Hour), FinishedAt: from.Add(time.Duration(h)*time.Hour + time.Minute),
			GateStatus: status,
		}
	}
	runs := []*run.Run{
		at(1, run.GateStatusSuccess),
		at(2, run.GateStatusSuccess),
		at(3, run.GateStatusMissing),
		at(4, run.GateStatusPending),
		at(5, run.GateStatusUnknown),
		at(6, ""),                     // not looked for
		at(-2, run.GateStatusMissing), // before the window
	}
	s := Summarize(runs, from, to)
	if s.GateStatusLooked != 5 {
		t.Errorf("looked = %d, want 5", s.GateStatusLooked)
	}
	want := map[run.GateStatus]int{
		run.GateStatusSuccess: 2, run.GateStatusMissing: 1, run.GateStatusPending: 1, run.GateStatusUnknown: 1,
	}
	if len(s.GateStatus) != len(want) {
		t.Errorf("by status %v, want %v", s.GateStatus, want)
	}
	for k, n := range want {
		if s.GateStatus[k] != n {
			t.Errorf("%s = %d, want %d (all: %v)", k, s.GateStatus[k], n, s.GateStatus)
		}
	}
}
