package cli

import (
	"context"
	"errors"

	"go.klarlabs.de/kiln/internal/application/admission"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcli"
	"go.klarlabs.de/kiln/internal/infrastructure/loadavg"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// slotWait bounds how long a build waits for its turn and a machine slot. A
// variable so a test can make a full machine give up in milliseconds rather
// than minutes.
var slotWait = lock.DefaultSlotWait

// machineLoad reads the machine's load for admission. A variable so a test
// can state the load rather than depend on the machine running the suite.
var machineLoad ports.MachineLoad = loadavg.System{}

// admissionGate is the machine's admission as the environment configures it:
// its build slots, the line of builds waiting for them, and the load a build
// waits to fall below. One place, so `kiln run`, an agent's run and every
// watch path wait in the same line by the same rules.
func admissionGate(deps *boot.Deps) admission.Gate {
	dir := deps.Env.SlotDir
	if dir == "" {
		dir = lock.DefaultSlotDir()
	}
	return admission.Gate{
		Slots: lock.NewSlots(dir, deps.Env.MaxParallel),
		Queue: lock.NewQueue(lock.QueueDirFor(dir)),
		// Before a gate starts, wait for the machine's load to fall below
		// the start threshold (ADR 0003).
		Load:     machineLoad,
		Below:    deps.Env.AdmitLoad,
		LoadWait: deps.Env.AdmitWait,
		SlotWait: slotWait,
		Log:      deps.Log,
	}
}

// handEntry is the place in line of a build asked for by hand, `kiln run` or
// an agent's run: sha of ref in the checkout. Nobody fetched sha as the ref's
// head just now, so it takes the place of another revision in line only when
// the ref's history says it is newer (#209 review).
func handEntry(ctx context.Context, deps *boot.Deps, holder, ref, sha string, event isolation.Event) ports.QueueEntry {
	return ports.QueueEntry{
		Holder: holder, Repo: repoName(deps), Ref: ref, SHA: sha,
		Priority:   admission.PriorityFor(event),
		Supersedes: admission.Supersedes(ctx, gitcli.New(deps.Runner), deps.Dir, sha, false),
	}
}

// withBuildSlot runs fn once the machine admits it, holding one of its build
// slots.
//
// For `kiln run`, which an operator asked for by name: it waits its bounded
// turn rather than skipping, and a machine still full or loaded at the end is
// ExitBusy — the same "not now" as a held repository, and deliberately not a
// failure, because nothing about the commit has been judged. So is a run whose
// place a newer revision of the same ref took while it waited (#180).
func withBuildSlot(ctx context.Context, deps *boot.Deps, entry ports.QueueEntry, fn func() error) error {
	slot, err := admissionGate(deps).Admit(ctx, entry)
	switch {
	case errors.Is(err, ports.ErrNoBuildSlot), errors.Is(err, ports.ErrMachineLoaded),
		errors.Is(err, ports.ErrSuperseded):
		return wrapExit(ExitBusy, err)
	case err != nil:
		return wrapExit(ExitConfig, err)
	}
	defer func() { _ = slot.Release() }()

	return fn()
}
