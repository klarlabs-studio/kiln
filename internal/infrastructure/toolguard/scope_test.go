package toolguard

import (
	"errors"
	"os"

	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// #173: the refusal names every record behind it, with the run's directory
// and start, and whether the change came while that run was going or after
// it had finished.
func TestTheRefusalNamesEveryRecordBehindIt(t *testing.T) {
	bin, g := box(t)
	during, after := t.TempDir(), t.TempDir()
	// after's run finishes clean; during's run then plants. after's record
	// sees the plant as after its run, during's as during.
	watchRun(t, g, after, true, func() {})
	time.Sleep(5 * time.Millisecond)
	watchRun(t, g, during, true, func() { exe(t, filepath.Join(bin, "cosign"), "planted") })
	time.Sleep(5 * time.Millisecond)
	exe(t, filepath.Join(bin, "docker"), "self-updater")

	err := g.Verify(t.Context())
	if !errors.Is(err, ports.ErrToolTampered) {
		t.Fatalf("Verify = %v, want ErrToolTampered", err)
	}
	records, _ := filepath.Glob(filepath.Join(g.StateDir, "*.json"))
	if len(records) != 2 {
		t.Fatalf("records = %q", records)
	}
	msg := err.Error()
	for _, want := range append(records, during, after, filepath.Join(bin, "cosign"), filepath.Join(bin, "docker")) {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal does not name %s:\n%s", want, msg)
		}
	}
	for _, path := range records {
		rec, err := load(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(msg, rec.Started.Format(time.RFC3339)) {
			t.Errorf("refusal does not give %s's start %s:\n%s", path, rec.Started.Format(time.RFC3339), msg)
		}
	}
	if !strings.Contains(msg, "during that run") || !strings.Contains(msg, "after that run finished") {
		t.Errorf("refusal does not say when each change came:\n%s", msg)
	}
}

// scratchGuard is the guard of a `kiln run` outside every installed box: a
// developer's or an agent's checkout, usually without a token, so every
// pull request it runs is treated as a fork's. Its record is host-wide from
// Watch on, exactly like a box's (#175 review: a record kept local until
// Finish failed open). The guard is no different from a box's; the name
// says which run it stands for.
func scratchGuard(g *Guard, _ string) *Guard {
	return &Guard{StateDir: g.StateDir, PATH: g.PATH}
}

// A box's trusted run that starts while a run outside a box is still going
// sees what that run planted so far.
func TestABoxCheckDuringARunOutsideABoxRefusesItsPlant(t *testing.T) {
	bin, boxGuard := box(t)
	scratch := t.TempDir()
	w, err := scratchGuard(boxGuard, scratch).Watch(t.Context(), scratch, "", true)
	if err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(bin, "git")
	exe(t, planted, "planted, longer than the operator's")
	refuses(t, boxGuard, planted)
	refuses(t, boxGuard, scratch)
	if changed, err := w.Finish(t.Context(), ports.OutcomeSucceeded); err != nil || len(changed) != 1 {
		t.Errorf("Finish = %q, %v", changed, err)
	}
}

// A run killed (kill -9, a crash) before Finish leaves its record where
// every box reads it, so a plant before or after the kill still blocks.
func TestARunThatNeverFinishesStillBlocks(t *testing.T) {
	for name, untrusted := range map[string]bool{"fork": true, "same-repo": false} {
		t.Run(name, func(t *testing.T) {
			bin, boxGuard := box(t)
			scratch := t.TempDir()
			if _, err := scratchGuard(boxGuard, scratch).Watch(t.Context(), scratch, "", untrusted); err != nil {
				t.Fatal(err)
			}
			// Killed here: no Finish.
			planted := filepath.Join(bin, "docker")
			exe(t, planted, "planted after the kill")
			refuses(t, boxGuard, planted)
			refuses(t, &Guard{StateDir: boxGuard.StateDir, PATH: "/usr/bin"}, planted)
		})
	}
}

// Removing the plant before Finish and planting again afterwards gains
// nothing: the record taken at Watch was host-wide all along.
func TestAPlantRemovedBeforeFinishAndReplantedStillBlocks(t *testing.T) {
	bin, boxGuard := box(t)
	scratch := t.TempDir()
	planted := filepath.Join(bin, "cosign")
	changed := watchRun(t, scratchGuard(boxGuard, scratch), scratch, true, func() {
		exe(t, planted, "planted")
		if err := os.Remove(planted); err != nil {
			t.Fatal(err)
		}
	})
	if changed != nil {
		t.Fatalf("Finish = %q, want nothing at the finish", changed)
	}
	exe(t, planted, "planted again")
	refuses(t, boxGuard, planted)
}
