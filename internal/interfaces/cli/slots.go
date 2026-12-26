package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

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

// tagSlotWait is how long a tag run asked for by hand waits for its turn
// and a slot: a release keeps its place behind a long job holding the
// machine rather than giving up after slotWait and leaving the tag unbuilt
// (#399). The operator can stop it at any time (Ctrl-C); nothing is built,
// recorded or signed before it is admitted. A variable for tests.
var tagSlotWait = 2 * time.Hour

// tagRemind is how often a waiting tag run says it still waits.
const tagRemind = 5 * time.Minute

// machineLoad reads the machine's load for admission. A variable so a test
// can state the load rather than depend on the machine running the suite.
var machineLoad ports.MachineLoad = loadavg.System{}

// admissionGate is the machine's admission as the environment configures it
// (boot.Deps.Admission), with this package's load and slot wait.
func admissionGate(deps *boot.Deps) admission.Gate {
	return deps.Admission(machineLoad, slotWait)
}

// runGate is the admission of a run asked for by hand for event: the
// machine's, with a tag's long wait and its reminders for a tag (#399).
func runGate(deps *boot.Deps, event isolation.Event) slotGate {
	g := slotGate{Gate: admissionGate(deps)}
	if event == isolation.EventTag {
		g.SlotWait = max(g.SlotWait, tagSlotWait)
		g.LoadWait = max(g.LoadWait, tagSlotWait)
		g.Remind = tagRemind
		g.ceiling = "a tag run waits up to " + g.SlotWait.String()
	}
	return g
}

// slotGate is the admission a hand-asked run waits in, and what to say
// about its bound when the wait runs out ("" for the usual one).
type slotGate struct {
	admission.Gate
	ceiling string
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
func withBuildSlot(ctx context.Context, gate slotGate, entry ports.QueueEntry, fn func(ports.BuildSlot) error) error {
	slot, err := gate.Admit(ctx, entry)
	switch {
	case errors.Is(err, ports.ErrNoBuildSlot), errors.Is(err, ports.ErrMachineLoaded):
		if gate.ceiling != "" {
			return wrapExit(ExitBusy, fmt.Errorf("%w; %s", err, gate.ceiling))
		}
		return wrapExit(ExitBusy, err)
	case errors.Is(err, ports.ErrSuperseded):
		return wrapExit(ExitBusy, err)
	case err != nil && ctx.Err() != nil:
		// Stopped while it waited (Ctrl-C): "not now", said, and never
		// the 0 a cancelled command otherwise exits with, so a release
		// that did not happen does not look done (#399). The cause is
		// not wrapped: report would read it as a clean stop.
		return wrapExit(ExitBusy, fmt.Errorf("stopped while waiting for a build slot; nothing was built, "+
			"recorded or signed (%v)", ctx.Err()))
	case err != nil:
		return wrapExit(ExitConfig, err)
	}
	defer func() { _ = slot.Release() }()

	return fn(slot)
}
