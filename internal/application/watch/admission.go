package watch

import (
	"context"
	"fmt"
	"math"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// DefaultAdmitPoll is how often a build held by the machine's load reads it
// again. The one-minute average moves slowly; reading faster only adds lines.
const DefaultAdmitPoll = 15 * time.Second

// admit holds a build that is about to start while the machine's load per core
// is at or above AdmitBelow, for at most AdmitWait. It returns nil once the
// load is below the threshold, ports.ErrMachineLoaded when the wait runs out,
// and ctx's error when the tick is cancelled.
//
// The build slot is already held. A box waits with its turn in hand, so the
// boxes on one machine do not all queue for the same dip and start together.
//
// A load that cannot be read admits the build: no reading claims nothing, and
// a box on a platform kiln cannot read must not stop building.
func (w *Watcher) admit(ctx context.Context, job Job) error {
	if w.Load == nil || w.AdmitBelow <= 0 {
		return nil
	}
	log := w.logger()
	load, err := w.Load.PerCore()
	if err != nil {
		log.Debug("could not read the machine load; starting", "err", err)
		return nil
	}
	if load < w.AdmitBelow {
		return nil
	}

	// Said before the wait, so a box that sits quiet explains itself.
	log.Info("waiting for the machine load to drop", "ref", job.Ref, "sha", run.ShortSHA(job.SHA),
		"load_per_core", round(load), "start_below", w.AdmitBelow, "wait", w.AdmitWait)
	if w.AdmitWait <= 0 {
		return loaded(load, w.AdmitBelow, 0)
	}

	start := time.Now()
	deadline := time.NewTimer(w.AdmitWait)
	defer deadline.Stop()
	poll := time.NewTicker(w.admitPoll())
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return loaded(load, w.AdmitBelow, w.AdmitWait)
		case <-poll.C:
			now, err := w.Load.PerCore()
			if err != nil {
				log.Debug("could not read the machine load; starting", "err", err)
				return nil
			}
			load = now
			if load < w.AdmitBelow {
				log.Info("machine load dropped; starting", "ref", job.Ref,
					"load_per_core", round(load), "waited", time.Since(start).Round(time.Second))
				return nil
			}
		}
	}
}

func (w *Watcher) admitPoll() time.Duration {
	if w.AdmitPoll > 0 {
		return w.AdmitPoll
	}
	return DefaultAdmitPoll
}

func loaded(load, threshold float64, waited time.Duration) error {
	return fmt.Errorf("%w: %.2f per core, start below %.2f (KILN_ADMIT_LOAD), waited %s (KILN_ADMIT_WAIT)",
		ports.ErrMachineLoaded, load, threshold, waited)
}

// round keeps a load readable in the log: two decimals say all there is.
func round(f float64) float64 {
	return math.Round(f*100) / 100
}
