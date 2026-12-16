package watch

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
)

// machineLoad is a settable load per core.
type machineLoad struct {
	mu      sync.Mutex
	perCore float64
}

func (m *machineLoad) PerCore() (float64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.perCore, nil
}

// gateCPU is the children's CPU time of a 10-core machine.
type gateCPU struct {
	mu   sync.Mutex
	used time.Duration
}

func (g *gateCPU) ChildrenCPU() (time.Duration, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.used, nil
}

func (g *gateCPU) CPUs() int { return 10 }

func (g *gateCPU) burn(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.used += d
}

func (m *machineLoad) set(v float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.perCore = v
}

// lexora's gate took a quiet 10-core Mac past the threshold by itself, and
// the box retried it as inconclusive 20 times in 7 hours (#211). After the
// bound the watch loop holds the commit for a day and says why; a new commit
// is gated again.
func TestAGateThatOversubscribesTheMachineByItselfIsNotRetriedPastTheBound(t *testing.T) {
	f := newFixture(t)
	load := &machineLoad{perCore: 0.5}
	gates := 0
	eng := *f.watcher.Engine
	eng.Load = load
	eng.OversubscribedAt = 3
	eng.LoadSample = 5 * time.Millisecond
	cpu := &gateCPU{}
	eng.GateCPU = cpu
	eng.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		gates++
		load.set(7)
		started := time.Now()
		time.Sleep(20 * time.Millisecond)
		// Every core, all the gate's own.
		cpu.burn(10 * time.Since(started))
		load.set(0.5)
		return ports.ErrGateFailed
	})
	f.watcher.Engine = &eng

	now := time.Now()
	for i := range engine.SelfOversubscribedLimit {
		f.watcher.Now = func() time.Time { return now.Add(time.Duration(i) * 2 * time.Hour) }
		if _, err := f.watcher.Once(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	if gates != engine.SelfOversubscribedLimit {
		t.Fatalf("gates = %d, want %d before the bound", gates, engine.SelfOversubscribedLimit)
	}

	f.watcher.Now = func() time.Time { return now.Add(12 * time.Hour) }
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 0 || gates != engine.SelfOversubscribedLimit {
		t.Fatalf("the gate ran again past the bound: %+v", res.Executed)
	}
	if len(res.Waiting) != 1 || !res.Waiting[0].Stopped || res.Waiting[0].Retry <= 0 {
		t.Fatalf("waiting = %+v, want the commit held as stopped", res.Waiting)
	}

	f.upstream.Commit("capped the gate", "app.txt", "two\n")
	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 {
		t.Errorf("a new commit was not gated: %+v", res)
	}
}
