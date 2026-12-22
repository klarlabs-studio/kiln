package runstats

import (
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// The gate's peak memory over a window (#192): every attempt whose gate ran
// and finished in it, trusted and untrusted apart, and the gates without a
// figure counted rather than read as zero.
func TestTheGatesPeakMemoryIsSummarised(t *testing.T) {
	from := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)
	at := func(h int, peak int64, untrusted bool, warden string) *run.Run {
		return &run.Run{
			Repo: "acme/app", Ref: "refs/heads/main", SHA: "c" + time.Duration(h).String(), Phase: run.PhaseSucceeded,
			StartedAt: from.Add(time.Duration(h) * time.Hour), FinishedAt: from.Add(time.Duration(h)*time.Hour + time.Minute),
			Timing: &run.Timing{Warden: warden, PeakRSS: peak, PeakRSSUntrusted: untrusted},
		}
	}
	const mib = 1 << 20
	runs := []*run.Run{
		at(1, 100*mib, false, "1m0s"),
		at(2, 300*mib, false, "1m0s"),
		at(3, 200*mib, false, "1m0s"),
		at(4, 900*mib, false, "1m0s"),
		at(5, 4000*mib, true, "1m0s"),   // a fork's: kept apart
		at(6, 0, false, "1m0s"),         // the gate ran, no figure
		at(7, 0, false, ""),             // no gate ran (a setup that failed): not counted
		at(-2, 5000*mib, false, "1m0s"), // before the window
	}
	s := Summarize(runs, from, to)
	if s.Memory != (MemoryStat{Runs: 4, P50: 200 * mib, P90: 900 * mib, Max: 900 * mib}) {
		t.Errorf("trusted %+v", s.Memory)
	}
	if s.UntrustedMemory != (MemoryStat{Runs: 1, P50: 4000 * mib, P90: 4000 * mib, Max: 4000 * mib}) {
		t.Errorf("untrusted %+v", s.UntrustedMemory)
	}
	if s.MemoryUnknown != 1 {
		t.Errorf("unknown %d, want 1: the gate that ran without a figure", s.MemoryUnknown)
	}
}

// Over enough gates the p90 and the max part: nearest rank, 18th of 20.
func TestThePeakMemorysP90IsNotItsMax(t *testing.T) {
	var peaks []int64
	for i := int64(20); i >= 1; i-- {
		peaks = append(peaks, i<<20)
	}
	if got := memoryStat(peaks); got != (MemoryStat{Runs: 20, P50: 10 << 20, P90: 18 << 20, Max: 20 << 20}) {
		t.Errorf("memoryStat = %+v", got)
	}
}
