package boot

import (
	"time"

	"go.klarlabs.de/kiln/internal/application/admission"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// Admission is the machine's admission as the environment configures it: its
// build slots, the line of builds waiting for them, and the load a build
// waits to fall below (ADR 0003). One place, so `kiln run`, an agent's run,
// kilnd and every watch path wait in the same line by the same rules (#196).
// load reads the machine's load; slotWait bounds the wait for a slot.
func (d *Deps) Admission(load ports.MachineLoad, slotWait time.Duration) admission.Gate {
	dir := slotDir(d.Env)
	return admission.Gate{
		Slots:    lock.NewSlots(dir, d.Env.MaxParallel),
		Publish:  lock.NewPublishLock(dir),
		Queue:    lock.NewQueue(lock.QueueDirFor(dir)),
		Load:     load,
		Below:    d.Env.AdmitLoad,
		LoadWait: d.Env.AdmitWait,
		SlotWait: slotWait,
		Log:      d.Log,
	}
}

// ToolsRerunTurn is the turn the boxes sharing this machine's slots take,
// one at a time, to rerun a commit only because kiln's tools changed (#414).
func (d *Deps) ToolsRerunTurn() *lock.Turn {
	return lock.NewToolsRerunTurn(slotDir(d.Env))
}

// slotDir is where the machine's build slots live, and the publish lock
// beside them: KILN_SLOT_DIR, or the user's own.
func slotDir(env envconfig.Env) string {
	if env.SlotDir != "" {
		return env.SlotDir
	}
	return lock.DefaultSlotDir()
}
