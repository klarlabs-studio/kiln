package runstats

import (
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// ADR 0021's dry count over a window: how many counted pushes would have
// reused their parent's proof, the gate time that would have saved, and
// what stopped the others, by condition.
func TestTheSameTreeCountIsSummed(t *testing.T) {
	from := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	to := from.Add(7 * 24 * time.Hour)
	at := func(d time.Duration, c *run.SameTreeCount, gate string) *run.Run {
		return &run.Run{ID: d.String(), StartedAt: from.Add(d), SameTree: c, Timing: &run.Timing{Gate: gate}}
	}
	would := &run.SameTreeCount{Would: true, Unrecorded: []int{5, 6}}
	runs := []*run.Run{
		at(time.Hour, would, "30m0s"),
		at(2*time.Hour, would, "25m0s"),
		at(3*time.Hour, &run.SameTreeCount{StoppedBy: 1}, "20m0s"),
		at(4*time.Hour, &run.SameTreeCount{StoppedBy: 1}, "20m0s"),
		at(5*time.Hour, &run.SameTreeCount{StoppedBy: 4}, "20m0s"),
		at(6*time.Hour, nil, "20m0s"),
		at(8*24*time.Hour, would, "30m0s"), // outside
	}
	got := Summarize(runs, from, to).SameTree
	if got.Counted != 5 || got.Would != 2 || got.WouldGate != 55*time.Minute {
		t.Errorf("counted %d, would %d (%s), want 5, 2 (55m0s)", got.Counted, got.Would, got.WouldGate)
	}
	if got.StoppedBy[1] != 2 || got.StoppedBy[4] != 1 || len(got.StoppedBy) != 2 {
		t.Errorf("stopped by %v, want condition 1 twice and 4 once", got.StoppedBy)
	}
}
