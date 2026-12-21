package watch

import (
	"context"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
)

// A commit that keeps failing for the box's reasons is held for a day after
// EnvironmentRetryLimit runs, and the loop says so (#303 review); a new
// commit is gated again.
func TestABoxFailureThatKeepsComingBackIsHeldForADay(t *testing.T) {
	f := newFixture(t)
	gates := 0
	eng := *f.watcher.Engine
	eng.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		gates++
		return ports.ErrHostFailed
	})
	f.watcher.Engine = &eng

	now := time.Now()
	for i := range engine.EnvironmentRetryLimit {
		f.watcher.Now = func() time.Time { return now.Add(time.Duration(i) * 2 * time.Hour) }
		if _, err := f.watcher.Once(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	if gates != engine.EnvironmentRetryLimit {
		t.Fatalf("gates = %d, want %d before the bound", gates, engine.EnvironmentRetryLimit)
	}

	f.watcher.Now = func() time.Time { return now.Add(time.Duration(engine.EnvironmentRetryLimit) * 2 * time.Hour) }
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 0 || gates != engine.EnvironmentRetryLimit {
		t.Fatalf("the gate ran again past the bound: %+v", res.Executed)
	}
	if len(res.Waiting) != 1 || !res.Waiting[0].Exhausted || res.Waiting[0].Retry <= engine.RetryCap {
		t.Fatalf("waiting = %+v, want the commit held for the daily retry", res.Waiting)
	}

	f.upstream.Commit("fixed the host", "app.txt", "two\n")
	if res, err = f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 {
		t.Errorf("a new commit was not gated: %+v", res)
	}
}
