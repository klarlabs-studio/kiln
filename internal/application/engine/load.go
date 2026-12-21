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

// SelfLoadShare is the share of the machine's CPU the gate's own process
// tree must have used, on average over the gate, for an inconclusive run to
// count against the gate (#211). Half the cores, all the gate's, on a machine
// past the threshold: the gate is the main source of the load. A gate that
// ran beside other work, however heavy, gets far less: on 10 cores with 35
// runnable processes of others, a gate running 4 gets about a tenth.
const SelfLoadShare = 0.5

// loadReading is what the gate's load watch saw, and the gate's own share of
// the machine's CPU.
type loadReading struct {
	start, peak     float64
	startSeen, seen bool
	share           float64
	shareSeen       bool
}

// gateCPU is the children's CPU time when a gate started.
type gateCPU struct {
	probe  ports.GateCPU
	before time.Duration
	ok     bool
}

func (e *Engine) startGateCPU() gateCPU {
	if e.GateCPU == nil {
		return gateCPU{}
	}
	before, err := e.GateCPU.ChildrenCPU()
	return gateCPU{probe: e.GateCPU, before: before, ok: err == nil}
}

// share is the gate's CPU over the wall time it took and the machine's
// cores: 1.0 is every core busy with the gate for the whole gate. A reading
// that fails is no reading, and claims nothing.
func (c gateCPU) share(took time.Duration) (float64, bool) {
	if !c.ok || took <= 0 {
		return 0, false
	}
	after, err := c.probe.ChildrenCPU()
	cpus := c.probe.CPUs()
	if err != nil || cpus < 1 || after < c.before {
		return 0, false
	}
	return float64(after-c.before) / (float64(took) * float64(cpus)), true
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
// The reading also says whose load it was (#211). The gate drove it when the
// machine was below the threshold as the gate started and the gate's own
// process tree used at least SelfLoadShare of the machine's CPU: a retry
// recreates that load, and Engine.boundSelfLoad stops the loop. Anything
// else is other work: load already there at the start, or load that arrived
// while a gate of modest CPU ran. A quiet start alone proves nothing, since
// admission only starts a gate below KILN_ADMIT_LOAD. The start reading is
// the one-minute average taken as the gate starts, so it lags; it only
// rules runs out, and the gate's CPU decides.
func (e *Engine) attributeLoad(err error, l loadReading) (*run.Load, error) {
	if err == nil || !l.seen || e.OversubscribedAt <= 0 || l.peak < e.OversubscribedAt {
		return nil, err
	}
	if !errors.Is(err, ports.ErrGateFailed) || errors.Is(err, ErrPhaseTimeout) {
		return nil, err
	}
	// The prover read the gate's whole output and found no timeout, kill or
	// lost worker in it (#304): a lint finding, a dependency conflict. Load
	// does not cause that, so the failure stays the commit's, and says the
	// load it ran under.
	if errors.Is(err, ports.ErrNoTimeoutSeen) {
		return nil, fmt.Errorf("%w (it failed with the load at %.1f per core, at or above %.1f, "+
			"but its output shows no timeout, kill or lost worker, so the load did not decide it)",
			err, l.peak, e.OversubscribedAt)
	}
	reading := &run.Load{
		Start: l.start, Peak: l.peak,
		GateDriven: l.startSeen && l.start < e.OversubscribedAt && l.shareSeen && l.share >= SelfLoadShare,
	}
	if l.shareSeen {
		reading.GateShare = l.share
	}
	whose := fmt.Sprintf("%.1f when the gate started", l.start)
	if l.shareSeen {
		whose += fmt.Sprintf("; the gate itself used %.0f%% of the machine's CPU", 100*l.share)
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
	return fmt.Errorf("%w: in %d gate runs in a row of this commit, the gate's own processes used most of "+
		"the machine's CPU while the load went past the threshold, so kiln retries it only once a day. "+
		"Cap the gate's parallelism (GOMAXPROCS, go test -p, a test runner's worker count, or "+
		"parallel: false in the warden config) and push; or retry by hand with kiln run --ref %s: %w",
		ports.ErrSelfOversubscribed, streak, r.Ref, err)
}
