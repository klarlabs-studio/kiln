package watch

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// busyLock is a publish lock in memory; holder is who holds it.
type busyLock struct {
	holder string
	takes  int
}

func (l *busyLock) TryTake(holder string) (ports.BuildSlot, error) {
	l.takes++
	if l.holder != "" {
		return nil, ports.ErrPublishRunning
	}
	l.holder = holder
	return lockRelease{l}, nil
}

type lockRelease struct{ l *busyLock }

func (r lockRelease) Release() error { r.l.holder = ""; return nil }

// A republish takes no build slot, but its start checks hold the publish
// lock as a build's do: while a sibling's publish holds it, the republish
// waits for the next tick and nothing runs; then it takes the lock, and
// gives it back.
func TestARepublishWaitsForThePublishLock(t *testing.T) {
	f := newFixture(t)
	notes := &proofBox{}
	f.watcher.Admission.Slots = &fakeSlots{free: 1}
	f.watcher.Engine.Notes = notes
	f.watcher.Engine.Republisher = notes
	f.watcher.Engine.NoteVerifier = trusted{}
	f.watcher.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		notes.gates++
		return nil
	})
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	f.watcher.Engine.Provenance = trusted{}
	lock := &busyLock{holder: "box-a publish"}
	f.watcher.Admission.Publish = lock

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 0 || len(res.Deferred) != 1 || notes.pushes != 1 {
		t.Fatalf("with the lock held: executed %+v, deferred %d, pushes %d; want the republish deferred", res.Executed, len(res.Deferred), notes.pushes)
	}

	lock.holder = ""
	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || res.Executed[0].Err != nil || !res.Executed[0].Run.Republished {
		t.Fatalf("with the lock free = %+v, want one republished run", res.Executed)
	}
	if lock.takes != 2 || lock.holder != "" {
		t.Errorf("takes = %d, holder = %q: want the lock taken for the republish and given back", lock.takes, lock.holder)
	}
	if errors.Is(res.Executed[0].Err, ports.ErrPublishRunning) {
		t.Error("the republish failed on the lock")
	}
}
