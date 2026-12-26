package cli

import (
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// #373: without pinned keys every run re-proves; doctor names what that
// cost on this box over the last 7 days, from the ledger's gate times.
func TestReproveCostCountsTheGatesOfTheLastWeek(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	gated := func(id string, ago time.Duration, gate string) *run.Run {
		return &run.Run{ID: id, StartedAt: now.Add(-ago), Phase: run.PhaseSucceeded, Timing: &run.Timing{Gate: gate}}
	}
	skipped := gated("skipped", time.Hour, "2s")
	skipped.Skipped = true
	runs := []*run.Run{
		gated("a", time.Hour, "17m23s"),
		gated("b", 3*24*time.Hour, "5m43s"),
		gated("too old", 8*24*time.Hour, "30m"),
		skipped,
		{ID: "no timing", StartedAt: now.Add(-time.Hour)},
		gated("unreadable", time.Hour, "soon"),
	}
	n, total := reproveCost(runs, now)
	if n != 2 || total != 23*time.Minute+6*time.Second {
		t.Errorf("reproveCost = %d runs, %s; want 2 runs, 23m6s", n, total)
	}
}

func TestDoctorNamesTheCostOfReprovingWithoutTrustedKeys(t *testing.T) {
	repoWith(t, publishingPipeline)
	ledger := store.NewFile(envconfig.DefaultDB)
	if err := ledger.Save(&run.Run{ID: "r1", StartedAt: time.Now().Add(-time.Hour), Phase: run.PhaseSucceeded,
		Timing: &run.Timing{Gate: "31m0s"}}); err != nil {
		t.Fatal(err)
	}
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "the last 7 days: 1 run re-proved, 31m0s of gate time") {
		t.Errorf("doctor does not name the re-prove cost:\n%s", out)
	}
}
