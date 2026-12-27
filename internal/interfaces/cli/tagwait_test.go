package cli

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// heldMachine takes the machine's only build slot and returns its release.
func heldMachine(t *testing.T) func() {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("KILN_SLOT_DIR", dir)
	t.Setenv("KILN_MAX_PARALLEL", "1")
	held, err := lock.NewSlots(dir, 1).TryAcquire("netrun slot job")
	if err != nil {
		t.Fatal(err)
	}
	// Once: the test's goroutine and its cleanup may both release it.
	var once sync.Once
	release := func() { once.Do(func() { _ = held.Release() }) }
	t.Cleanup(release)
	return release
}

// shortWaits makes the usual wait 50ms and a tag run's tag.
func shortWaits(t *testing.T, tag time.Duration) {
	t.Helper()
	savedUsual, savedTag := slotWait, tagSlotWait
	slotWait, tagSlotWait = 50*time.Millisecond, tag
	t.Cleanup(func() { slotWait, tagSlotWait = savedUsual, savedTag })
}

// #399: a tag run keeps its place past the usual wait and is admitted
// when the slot frees, rather than giving up and leaving the release
// unbuilt.
func TestATagRunWaitsPastTheUsualWait(t *testing.T) {
	repoWith(t, "")
	release := heldMachine(t)
	shortWaits(t, time.Minute)
	go func() {
		time.Sleep(500 * time.Millisecond)
		release()
	}()

	_, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "tag", "--ref", "refs/tags/v1.0.0", "--quiet")
	if code == ExitBusy || strings.Contains(errOut, "build slot") {
		t.Errorf("the tag run gave up at the usual wait (exit %d):\n%s", code, errOut)
	}
}

// At its ceiling a tag run gives up as any run does, "not now", and says
// how long a tag run waits.
func TestATagRunGivesUpAtItsCeiling(t *testing.T) {
	repoWith(t, "")
	heldMachine(t)
	shortWaits(t, 300*time.Millisecond)

	_, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "tag", "--ref", "refs/tags/v1.0.0", "--quiet")
	if code != ExitBusy {
		t.Errorf("exit %d, want %d:\n%s", code, ExitBusy, errOut)
	}
	if !strings.Contains(errOut, "a tag run waits up to 300ms") {
		t.Errorf("stderr does not name the tag run's ceiling:\n%s", errOut)
	}
}

// Every other event keeps the usual wait.
func TestAPushRunKeepsTheUsualWait(t *testing.T) {
	repoWith(t, "")
	heldMachine(t)
	shortWaits(t, time.Hour)

	start := time.Now()
	_, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--quiet")
	if code != ExitBusy {
		t.Errorf("exit %d, want %d:\n%s", code, ExitBusy, errOut)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("a push run waited %s: it took the tag run's ceiling", took)
	}
	if strings.Contains(errOut, "a tag run waits") {
		t.Errorf("a push run talks of the tag ceiling:\n%s", errOut)
	}
}

// Stopped while it waits (Ctrl-C), a tag run says that nothing was built
// and exits "not now", never 0: a release that did not happen must not
// look done. Nothing is recorded.
func TestATagRunStoppedWhileWaitingSaysNothingWasBuilt(t *testing.T) {
	repoWith(t, "")
	heldMachine(t)
	shortWaits(t, time.Minute)
	// As Ctrl-C does: main's signal context is cancelled, once the run
	// waits for the slot: when its place is in the machine's queue, which
	// it takes right before it waits. Not after a fixed time: on a loaded
	// machine that lands in an earlier phase (TestARunStoppedBeforeItsBuild
	// NeverExitsZero covers those).
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go cancelWhenWaiting(ctx, t, cancel)

	var out, errb bytes.Buffer
	code := Main(ctx, []string{"run", "--sha", "HEAD", "--event", "tag", "--ref", "refs/tags/v1.0.0", "--quiet"},
		IO{Out: &out, Err: &errb})
	if code != ExitBusy {
		t.Errorf("exit %d, want %d:\n%s", code, ExitBusy, errb.String())
	}
	if !strings.Contains(errb.String(), "stopped while waiting for a build slot; nothing was built") {
		t.Errorf("stderr does not say nothing was built:\n%s", errb.String())
	}
	if runs, err := store.NewFile(envconfig.DefaultDB).List(); err == nil && len(runs) > 0 {
		t.Errorf("a stopped wait recorded %d run(s)", len(runs))
	}
}

// Only a tag run is reminded of and given the long wait.
func TestOnlyATagRunGetsTheLongWaitAndReminders(t *testing.T) {
	shortWaits(t, time.Hour)
	deps := &boot.Deps{}
	tag := runGate(deps, isolation.EventTag)
	if tag.SlotWait != time.Hour || tag.LoadWait < time.Hour || tag.Remind != tagRemind {
		t.Errorf("tag gate: slot wait %s, load wait %s, remind %s", tag.SlotWait, tag.LoadWait, tag.Remind)
	}
	for _, ev := range []isolation.Event{isolation.EventPush, isolation.EventPullRequest} {
		g := runGate(deps, ev)
		if g.SlotWait != 50*time.Millisecond || g.Remind != 0 || g.ceiling != "" {
			t.Errorf("%s gate: slot wait %s, remind %s, ceiling %q", ev, g.SlotWait, g.Remind, g.ceiling)
		}
	}
}

// cancelWhenWaiting cancels once a build waits in the machine's queue of
// KILN_SLOT_DIR, or after a minute, which fails the test that waits on it.
func cancelWhenWaiting(ctx context.Context, t *testing.T, cancel context.CancelFunc) {
	queue := lock.QueueDirFor(os.Getenv("KILN_SLOT_DIR"))
	deadline := time.Now().Add(time.Minute)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		if entries, _ := os.ReadDir(queue); slices.ContainsFunc(entries, func(e os.DirEntry) bool {
			return !strings.HasPrefix(e.Name(), ".")
		}) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if time.Now().After(deadline) {
		t.Error("the run never waited in the machine's queue")
	}
	cancel()
}
