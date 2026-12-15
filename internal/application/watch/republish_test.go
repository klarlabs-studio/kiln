package watch

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// proofBox is a box whose note did not reach the remote until republished.
// Its first push — kiln's, in the gate's own run (#193) — fails, as a
// network blip would.
type proofBox struct {
	boxNotes
	pushes int
}

func (b *proofBox) PushNote(context.Context, string, string, string, string) error {
	b.pushes++
	if b.pushes == 1 {
		return errors.New("Could not resolve host: github.com")
	}
	b.published = true
	return nil
}

func (b *proofBox) RemoteNoteMatches(context.Context, string, string, string, string) (bool, error) {
	return b.published, nil
}

func (b *proofBox) WardenPostsStatus(context.Context, string, string) (bool, error) {
	return false, nil
}

type trusted struct{}

func (trusted) VerifyNote(context.Context, string, string, string, isolation.Policy) ports.ProvenanceResult {
	return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
}

func (trusted) Verify(context.Context, string, string, isolation.Policy) ports.ProvenanceResult {
	return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
}

// #188 end to end: the gate passes and its note cannot be pushed; the next
// tick publishes that note without running the gate, without a build slot,
// and the commit settles. One expensive gate in all.
func TestAnUnpublishedProofIsRepublishedOnTheNextTickWithoutASlot(t *testing.T) {
	f := newFixture(t)
	notes := &proofBox{}
	slots := &fakeSlots{free: 1}
	proved := 0
	f.watcher.Admission.Slots = slots
	f.watcher.Engine.Notes = notes
	f.watcher.Engine.Republisher = notes
	f.watcher.Engine.NoteVerifier = trusted{}
	f.watcher.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		proved++
		notes.gates++
		return nil
	})

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || !errors.Is(res.Executed[0].Err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("tick 1 = %+v", res.Executed)
	}
	// The note on the box is now the trusted proof warden verifies.
	f.watcher.Engine.Provenance = trusted{}
	tries := slots.tries

	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || res.Executed[0].Err != nil || !res.Executed[0].Run.Republished {
		t.Fatalf("tick 2 = %+v, want one republished run", res.Executed)
	}
	if proved != 1 || notes.pushes != 2 {
		t.Errorf("proved = %d, pushes = %d", proved, notes.pushes)
	}
	if slots.tries != tries {
		t.Error("a republish took a build slot")
	}

	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skipped) != 1 || len(res.Executed) != 0 {
		t.Errorf("tick 3: skipped = %+v executed = %+v, want it settled", res.Skipped, res.Executed)
	}
}

// A run that went through the slot records how long it queued for it.
func TestAGateRunRecordsItsQueueTime(t *testing.T) {
	f := newFixture(t)
	f.watcher.Admission.Slots = &fakeSlots{free: 1}
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || res.Executed[0].Run.Timing == nil || res.Executed[0].Run.Timing.Gate == "" {
		t.Fatalf("executed = %+v", res.Executed)
	}
}
