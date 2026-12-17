package admission

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// pr is pull request n of repo, as a box's tick asks for it.
func pr(repo string, n int) ports.QueueEntry {
	return ports.QueueEntry{
		Holder: fmt.Sprintf("kiln watch /boxes/%s PR #%d", repo, n), Repo: "org/" + repo,
		Ref: fmt.Sprintf("refs/pull/%d/head", n), SHA: fmt.Sprintf("%s-%d", repo, n),
		Priority: ports.PriorityChange, Fetched: true,
	}
}

// startLog records the builds in the order they took the slot.
type startLog struct {
	mu      sync.Mutex
	started []string
	at      map[string]time.Time
}

func (l *startLog) add(who string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.started = append(l.started, who)
	if l.at == nil {
		l.at = map[string]time.Time{}
	}
	l.at[who] = time.Now()
}

func (l *startLog) order() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.started)
}

// box runs a box's ticks the way `kiln watch --once` does, until every job
// is built or ctx ends: each tick asks for its jobs in order, builds each one
// it is admitted for (holding the slot for build), and at the first deferral
// reserves the rest and ends the tick. The next tick starts gap later.
func box(ctx context.Context, g Gate, jobs []ports.QueueEntry, build, gap time.Duration, log *startLog) error {
	built := map[string]bool{}
	for len(built) < len(jobs) {
		deferred := false
		for _, job := range jobs {
			if built[job.Holder] {
				continue
			}
			if deferred {
				if _, err := g.Reserve(ctx, job); err != nil {
					return err
				}
				continue
			}
			slot, err := g.Admit(ctx, job)
			switch {
			case errors.Is(err, ports.ErrNoBuildSlot):
				deferred = true
				continue
			case err != nil:
				return err
			}
			log.add(job.Holder)
			select {
			case <-ctx.Done():
			case <-time.After(build):
			}
			_ = slot.Release()
			built[job.Holder] = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(gap):
		}
	}
	return nil
}

// The #217 acceptance on the real flock slots and file queue: two boxes, one
// slot. Box r has a backlog of four pull requests; box s has one, and each of
// its ticks gives up at once on a full machine and is gone until the next.
// Without a turn, r takes the slot again the moment it lets go, PR after PR,
// and s, never in line at that moment, waits out r's whole backlog. With it,
// s builds right after r's first build, and r still builds all four.
func TestABoxWithABacklogTakesTurnsWithABoxThatDeferred(t *testing.T) {
	dir := t.TempDir()
	const grace = 20 * time.Second
	queue := lock.NewQueue(lock.QueueDirFor(dir)).WithHandoff(grace, 0)
	slots := lock.NewSlots(dir, 1)
	patient := Gate{Slots: slots, Queue: queue, SlotWait: time.Minute, Poll: time.Millisecond}
	impatient := patient
	impatient.SlotWait = 0

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var log startLog
	backlog := []ports.QueueEntry{pr("r", 1), pr("r", 2), pr("r", 3), pr("r", 4)}

	rDone := make(chan error, 1)
	go func() { rDone <- box(ctx, patient, backlog, 60*time.Millisecond, time.Millisecond, &log) }()
	eventually(t, "r's first build to start", func() bool { return len(log.order()) == 1 })

	sDone := make(chan error, 1)
	asked := time.Now()
	go func() {
		sDone <- box(ctx, impatient, []ports.QueueEntry{pr("s", 1)}, 10*time.Millisecond, 15*time.Millisecond, &log)
	}()

	for name, done := range map[string]chan error{"r": rDone, "s": sDone} {
		if err := <-done; err != nil {
			t.Fatalf("box %s: %v", name, err)
		}
	}
	want := []string{pr("r", 1).Holder, pr("s", 1).Holder, pr("r", 2).Holder, pr("r", 3).Holder, pr("r", 4).Holder}
	if got := log.order(); !slices.Equal(got, want) {
		t.Errorf("builds started in order %v, want s right after r's first: %v", got, want)
	}
	// Bounded: s took the slot at r's first hand-off, long before the grace
	// for an absent box could have run out. The order above is the proof;
	// this only says it did not get there by r giving up on it.
	if waited := log.at[pr("s", 1).Holder].Sub(asked); waited >= grace/2 {
		t.Errorf("s waited %s for the slot", waited)
	}
}

// No starvation of the box that built last: when the box that deferred does
// not come back, the box with the backlog waits for it no longer than the
// handoff grace, then builds on.
func TestTheBoxThatBuiltLastWaitsForAnAbsentBoxOnlyForTheGrace(t *testing.T) {
	dir := t.TempDir()
	const grace = 300 * time.Millisecond
	queue := lock.NewQueue(lock.QueueDirFor(dir)).WithHandoff(grace, 0)
	g := Gate{Slots: lock.NewSlots(dir, 1), Queue: queue, SlotWait: time.Minute, Poll: time.Millisecond}

	first, err := g.Admit(t.Context(), pr("r", 1))
	if err != nil {
		t.Fatal(err)
	}
	// s asks once while r builds, defers and is never seen again. Its place
	// is kept no earlier than this, so r's wait is measured from no later
	// than the place's own date, however slowly the machine runs.
	once := g
	once.SlotWait = 0
	kept := time.Now()
	if _, err := once.Admit(t.Context(), pr("s", 1)); !errors.Is(err, ports.ErrNoBuildSlot) {
		t.Fatalf("s: %v, want a deferral", err)
	}
	_ = first.Release()

	second, err := g.Admit(t.Context(), pr("r", 2))
	if err != nil {
		t.Fatalf("r's second build: %v", err)
	}
	defer func() { _ = second.Release() }()
	waited := time.Since(kept)
	// A file's date and the wall clock may differ by the file system's
	// resolution, never by more.
	if waited < grace-10*time.Millisecond {
		t.Errorf("r built again %s after s deferred, want it to wait for s %s", waited, grace)
	}
	if waited > grace+15*time.Second {
		t.Errorf("r waited %s for an absent box, want about %s", waited, grace)
	}
}
