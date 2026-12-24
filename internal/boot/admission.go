package boot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.klarlabs.de/kiln/internal/application/admission"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// Admission is the machine's admission as the environment configures it: its
// build slots, the line of builds waiting for them, and the load a build
// waits to fall below (ADR 0003). One place, so `kiln run`, an agent's run,
// kilnd and every watch path wait in the same line by the same rules (#196).
// load reads the machine's load; slotWait bounds the wait for a slot.
func (d *Deps) Admission(load ports.MachineLoad, slotWait time.Duration) admission.Gate {
	dir := d.Env.SlotDir
	if dir == "" {
		dir = lock.DefaultSlotDir()
	}
	gate := admission.Gate{
		Slots:    lock.NewSlots(dir, d.Env.MaxParallel),
		Queue:    lock.NewQueue(lock.QueueDirFor(dir)),
		Load:     load,
		Below:    d.Env.AdmitLoad,
		LoadWait: d.Env.AdmitWait,
		SlotWait: slotWait,
		Log:      d.Log,
	}
	if d.Env.SharedUser {
		gate.User = userRunLock()
	}
	return gate
}

// userRunLock is the run lock in the home of the user running kiln. Without
// a home there is no lock to take, and every run fails saying so rather than
// building without it.
func userRunLock() ports.UserRunLock {
	home, err := os.UserHomeDir()
	if err == nil && !filepath.IsAbs(home) {
		err = errors.New("HOME is not an absolute path")
	}
	if err != nil {
		return noHome{err: err}
	}
	return lock.NewUserRunLock(lock.UserRunLockPath(home))
}

// noHome is the user run lock of a user without a home.
type noHome struct{ err error }

func (n noHome) TryAcquire(string) (ports.BuildSlot, error) {
	return nil, fmt.Errorf("KILN_SHARED_USER=1 needs the user's run lock in its home: %w", n.err)
}
