package toolguard

import (
	"errors"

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

// localGuard is the guard of a `kiln run` outside every installed box: a
// developer's or an agent's checkout, usually without a token, so every
// pull request it runs is treated as a fork's.
func localGuard(g *Guard, dir string) *Guard {
	return &Guard{StateDir: g.StateDir, PATH: g.PATH, Local: dir}
}

// #173, problem 1: two token-less runs in /tmp clones left records every
// box on the host was checked against, and the next relink stopped them
// all. A run outside a box keeps its record to its own directory.
func TestARunOutsideABoxKeepsItsRecordToItsDirectory(t *testing.T) {
	bin, boxGuard := box(t)
	scratch := t.TempDir()
	local := localGuard(boxGuard, scratch)
	if changed := watchRun(t, local, scratch, true, func() {}); changed != nil {
		t.Fatalf("Finish = %q", changed)
	}
	if records, _ := filepath.Glob(filepath.Join(boxGuard.StateDir, "*.json")); len(records) != 0 {
		t.Errorf("a run outside a box left host-wide records %q", records)
	}
	exe(t, filepath.Join(bin, "go"), "brew upgrade")
	passes(t, boxGuard)
	// Its own directory's next trusted run still refuses.
	refuses(t, local, filepath.Join(bin, "go"))
	refuses(t, local, scratch)
	// Another directory outside a box is not held by it either.
	passes(t, localGuard(boxGuard, t.TempDir()))
	// The acknowledgement reaches it.
	if acked, err := local.Ack(t.Context(), ""); err != nil || len(acked) != 1 {
		t.Fatalf("Ack = %+v, %v", acked, err)
	}
	passes(t, local)
}

// What an untrusted run outside a box changes while it runs is not its own
// business: the binaries are the user's, so every box refuses (fail closed).
func TestAPlantDuringARunOutsideABoxStillStopsEveryBox(t *testing.T) {
	bin, boxGuard := box(t)
	scratch := t.TempDir()
	planted := filepath.Join(bin, "git")
	changed := watchRun(t, localGuard(boxGuard, scratch), scratch, true, func() {
		exe(t, planted, "planted, longer than the operator's")
	})
	if len(changed) != 1 || changed[0] != planted {
		t.Fatalf("Finish = %q, want [%s]", changed, planted)
	}
	refuses(t, boxGuard, planted)
	refuses(t, boxGuard, scratch)
	if _, err := boxGuard.Ack(t.Context(), scratch); err != nil {
		t.Fatal(err)
	}
	passes(t, boxGuard)
}

// A guard outside a box still reads every box's records: a box's fork run
// reaches a local trusted run as much as another box's.
func TestARunOutsideABoxIsHeldByTheBoxesRecords(t *testing.T) {
	bin, boxGuard := box(t)
	watchAndFinish(t, boxGuard, func() {})
	exe(t, filepath.Join(bin, "cosign"), "planted later")
	refuses(t, localGuard(boxGuard, t.TempDir()), filepath.Join(bin, "cosign"))
}

// A guard scoped to one directory watching another records host-wide: the
// scope is only ever the guard's own directory (fail closed).
func TestALocalGuardWatchingAnotherDirectoryRecordsHostWide(t *testing.T) {
	_, boxGuard := box(t)
	local := localGuard(boxGuard, t.TempDir())
	watchRun(t, local, t.TempDir(), true, func() {})
	if records, _ := filepath.Glob(filepath.Join(boxGuard.StateDir, "*.json")); len(records) != 1 {
		t.Errorf("records = %q, want one host-wide", records)
	}
}
