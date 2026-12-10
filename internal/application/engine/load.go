package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// DefaultLoadSample is how often the load is read while a gate runs. The
// one-minute load average moves slowly, so a few readings a minute catch a
// spike without costing anything.
const DefaultLoadSample = 10 * time.Second

// loadPeak records the highest load per core seen while a gate runs.
type loadPeak struct {
	mu   sync.Mutex
	peak float64
	seen bool
	stop func()
	done chan struct{}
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

// finish stops sampling, takes a last reading, and returns the peak.
func (p *loadPeak) finish(load ports.MachineLoad) (float64, bool) {
	p.stop()
	<-p.done
	if load != nil {
		p.sample(load)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peak, p.seen
}

// attributeLoad turns a gate rejection on an oversubscribed machine into
// ErrOversubscribed, which the retry policy treats as the box's failure.
//
// Only a rejection: a gate that could not run, timed out, or passed keeps its
// own meaning. A pass under load is still a pass, because load makes a sound
// change fail on a deadline, not an unsound one pass.
func (e *Engine) attributeLoad(err error, peak float64, seen bool) error {
	if err == nil || !seen || e.OversubscribedAt <= 0 || peak < e.OversubscribedAt {
		return err
	}
	if !errors.Is(err, ports.ErrGateFailed) || errors.Is(err, ErrPhaseTimeout) {
		return err
	}
	return fmt.Errorf("%w (load peaked at %.1f per core, at or above %.1f; KILN_OVERSUBSCRIBED_LOAD): %w",
		ports.ErrOversubscribed, peak, e.OversubscribedAt, err)
}
