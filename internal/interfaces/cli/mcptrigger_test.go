package cli

import (
	"path/filepath"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
	"go.klarlabs.de/kiln/internal/interfaces/mcpsrv"
)

// An agent's kiln_run is a run by hand, as kiln run is (#192): the ledger
// says so, and a second one of the same commit is its second attempt.
func TestAnAgentsRunIsRecordedAsByHand(t *testing.T) {
	f, proved := mcpFacade(t)
	ledger := store.NewFile(filepath.Join(f.deps.Dir, ".kiln", "state.json"))
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := f.Run(t.Context(), mcpsrv.RunRequest{SHA: "HEAD", Event: isolation.EventPullRequest, Fork: true}); err != nil {
			t.Fatalf("kiln_run %d: %v", attempt, err)
		}
		r, err := ledger.Latest()
		if err != nil {
			t.Fatal(err)
		}
		if string(r.Trigger) != "by_hand" || r.Attempt != attempt {
			t.Errorf("run %d: trigger %q, attempt %d; want \"by_hand\", %d", attempt, r.Trigger, r.Attempt, attempt)
		}
	}
	if *proved != 2 {
		t.Errorf("the gate ran %d times, want 2", *proved)
	}
}
