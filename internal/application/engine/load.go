package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// DefaultLoadSample is how often the load is read while a gate runs. The
// one-minute load average moves slowly, so a few readings a minute catch a
// spike without costing anything.
const DefaultLoadSample = 10 * time.Second

// loadPeak records the load per core when a gate starts and the highest
// seen while it runs.
type loadPeak struct {
	mu        sync.Mutex
	start     float64
	startSeen bool
	peak      float64
	seen      bool
	stop      func()
	done      chan struct{}
}

// watchLoad samples the machine's load until the returned peak is stopped.
// With no probe or no threshold it samples nothing.
func (e *Engine) watchLoad(ctx context.Context) *loadPeak {
	p := &loadPeak{done: make(chan struct{})}
	if e.Load == nil || e.OversubscribedAt <= 0 {
		close(p.done)
		p.stop = func() {}
		return p
	}
	every := e.LoadSample
	if every <= 0 {
		every = DefaultLoadSample
	}
	ctx, cancel := context.WithCancel(ctx)
	p.stop = cancel
	p.sample(e.Load)
	p.mu.Lock()
	p.start, p.startSeen = p.peak, p.seen
	p.mu.Unlock()
	go func() {
		defer close(p.done)
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				p.sample(e.Load)
			}
		}
	}()
	return p
}

// sample keeps the higher of the peak and one reading. A reading that fails
// is not a reading: with nothing to go on, kiln claims nothing.
func (p *loadPeak) sample(load ports.MachineLoad) {
	v, err := load.PerCore()
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.seen || v > p.peak {
		p.peak, p.seen = v, true
	}
}

// loadReading is what the gate's load watch saw.
type loadReading struct {
	start, peak     float64
	startSeen, seen bool
}

// finish stops sampling, takes a last reading, and returns what was seen.
func (p *loadPeak) finish(load ports.MachineLoad) loadReading {
	p.stop()
	<-p.done
	if load != nil {
		p.sample(load)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return loadReading{start: p.start, startSeen: p.startSeen, peak: p.peak, seen: p.seen}
}

// attributeLoad turns a gate rejection on an oversubscribed machine into
// ErrOversubscribed, which the retry policy treats as the box's failure, and
// returns the load it read, for the run's record.
//
// Only a rejection: a gate that could not run, timed out, or passed keeps its
// own meaning. A pass under load is still a pass, because load makes a sound
// change fail on a deadline, not an unsound one pass.
//
// The reading also says whose load it likely was (#211). A machine already
// at the threshold when the gate started was busy with other work, and a
// retry on a quieter machine is the answer. A machine below it that got
// there while the gate ran was most likely taken there by the gate, and a
// retry recreates the load: Engine.boundSelfLoad stops that loop.
func (e *Engine) attributeLoad(err error, l loadReading) (*run.Load, error) {
	if err == nil || !l.seen || e.OversubscribedAt <= 0 || l.peak < e.OversubscribedAt {
		return nil, err
	}
	if !errors.Is(err, ports.ErrGateFailed) || errors.Is(err, ErrPhaseTimeout) {
		return nil, err
	}
	reading := &run.Load{Start: l.start, Peak: l.peak, GateDriven: l.startSeen && l.start < e.OversubscribedAt}
	whose := "it was already there when the gate started"
	if reading.GateDriven {
		whose = fmt.Sprintf("up from %.1f when the gate started", l.start)
	}
	return reading, fmt.Errorf("%w (load peaked at %.1f per core, %s; at or above %.1f is KILN_OVERSUBSCRIBED_LOAD): %w",
		ports.ErrOversubscribed, l.peak, whose, e.OversubscribedAt, err)
}

// boundSelfLoad turns the inconclusive run r into ErrSelfOversubscribed when
// it completes SelfOversubscribedLimit gate-driven inconclusives in a row for
// its commit under its inputs. Decide then stops retrying the commit, and the
// check says why and what fixes it.
func (e *Engine) boundSelfLoad(err error, r *run.Run) error {
	if r.Load == nil || !r.Load.GateDriven {
		return err
	}
	streak := gateDrivenStreak(e.Store, r.SHA, r.Ref, r.Inputs, r.ID) + 1
	if streak < SelfOversubscribedLimit {
		return err
	}
	return fmt.Errorf("%w: %d gate runs in a row of this commit took a quiet machine past the threshold "+
		"and failed, so kiln stops retrying it on its own. Cap the gate's parallelism "+
		"(GOMAXPROCS, go test -p, a test runner's worker count, or parallel: false in the warden "+
		"config) and push; or retry by hand with kiln run --ref %s: %w",
		ports.ErrSelfOversubscribed, streak, r.Ref, err)
}
