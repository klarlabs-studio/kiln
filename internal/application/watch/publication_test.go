package watch

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
)

// boxNotes stands in for the box's refs/notes/warden and the remote's:
// published means the remote holds the box's note. Each gate writes a new
// note, and warden posts its own status, so kiln does not push one itself.
type boxNotes struct {
	published bool
	gates     int
}

func (n *boxNotes) Published(context.Context, string, string, string) (bool, error) {
	return n.published, nil
}

func (n *boxNotes) LocalNote(context.Context, string, string) (string, error) {
	if n.gates == 0 {
		return "", nil
	}
	return fmt.Sprintf("note-%d", n.gates), nil
}

func (n *boxNotes) PushNote(context.Context, string, string, string, string) error {
	return errors.New("boxNotes: kiln does not push where warden posts its status")
}

func (n *boxNotes) RemoteNoteMatches(context.Context, string, string, string, string) (bool, error) {
	return n.published, nil
}

func (n *boxNotes) RemoteNote(ctx context.Context, _, _, _ string) (string, error) {
	if !n.published {
		return "", nil
	}
	return n.LocalNote(ctx, "", "")
}

func (n *boxNotes) WardenPostsStatus(context.Context, string, string) (bool, error) {
	return true, nil
}

// #79, end to end over a real clone: the gate passes, warden cannot push its
// note, and the tick must neither record the commit as built nor go quiet
// about it. The box then recovers on its own once the note can be published.
func TestAnUnpublishedNoteIsRetriedUntilItIsPublishedThenSettles(t *testing.T) {
	f := newFixture(t)
	notes := &boxNotes{}
	proved := 0
	f.watcher.Engine.Notes, f.watcher.Engine.Republisher = notes, notes
	f.watcher.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		proved++
		notes.gates++
		return nil
	})

	// Tick 1: warden passed and exited 0, its notes push failed.
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || !errors.Is(res.Executed[0].Err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("tick 1 executed = %+v, want one run failing with ErrProvenanceUnpublished", res.Executed)
	}

	// Tick 2, straight after: waiting on the backoff, and saying so — not
	// "already built", which is the line #79's box logged for two days.
	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skipped) != 0 {
		t.Errorf("reported as already built: %+v", res.Skipped)
	}
	if len(res.Waiting) != 1 || res.Waiting[0].Retry <= 0 {
		t.Fatalf("waiting = %+v, want the job with a retry time", res.Waiting)
	}

	// Tick 3, after the backoff, with the remote reachable again: the gate
	// runs again (so warden publishes the note and posts warden/gate) and the
	// commit settles.
	notes.published = true
	later := time.Now().Add(engine.RetryBase + time.Minute)
	f.watcher.Now = func() time.Time { return later }
	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || res.Executed[0].Err != nil {
		t.Fatalf("tick 3 executed = %+v, want a recovered run", res.Executed)
	}
	if proved != 2 {
		t.Errorf("proved %d times, want 2: the recovery must re-run the gate", proved)
	}

	// Tick 4: now it is built.
	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Skipped) != 1 || len(res.Executed) != 0 {
		t.Errorf("tick 4: skipped = %+v executed = %+v, want it settled", res.Skipped, res.Executed)
	}
}
