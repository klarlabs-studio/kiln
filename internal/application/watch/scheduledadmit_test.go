package watch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
)

// alwaysDue is a schedule on which every task is due, recording what fired.
type alwaysDue struct{ fired []string }

func (s *alwaysDue) DueAt(string, time.Duration, time.Time) (bool, error) { return true, nil }
func (s *alwaysDue) Fired(task string, _ time.Time) error {
	s.fired = append(s.fired, task)
	return nil
}

// slotTasks records the slots held while a scheduled task runs.
type slotTasks struct {
	slots *fakeSlots
	held  []int
}

func (s *slotTasks) Run(_ context.Context, req ports.TaskRequest) ports.TaskResult {
	s.held = append(s.held, s.slots.held)
	return ports.TaskResult{Name: req.Name}
}

func (s *slotTasks) Propose(context.Context, ports.TaskRequest, config.PullRequest, ports.PullProposer) (ports.Proposal, error) {
	return ports.Proposal{}, nil
}

func (s *slotTasks) Keep(string, string, []string) ([]ports.KeptFile, error) { return nil, nil }
func (s *slotTasks) KeepDir(root, _, _ string) string                        { return root }
func (s *slotTasks) Sweep(string, int) error                                 { return nil }

func scheduledPipeline(t *testing.T) config.Pipeline {
	t.Helper()
	p, err := config.Parse(strings.NewReader(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
watch:
  remote: origin
  ref: main
tasks:
  nightly:
    on: [schedule]
    every: 24h
    run: "true"
`))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// #196: a scheduled task ran inside the tick, before any job, with no build
// slot and no load check: a nightly full build competed with whatever held
// the slot. It now waits in the machine's line like a job, after the tick's
// jobs, so discovery never waits behind it.
func TestAScheduledTaskRunsHoldingABuildSlot(t *testing.T) {
	f := newFixture(t)
	f.alreadyWatching(t)
	f.watcher.Pipeline = scheduledPipeline(t)
	sched := &alwaysDue{}
	f.watcher.Schedule = sched
	slots := &fakeSlots{free: 1}
	f.watcher.Admission.Slots = slots
	tasks := &slotTasks{slots: slots}
	eng := *f.watcher.Engine
	eng.Tasks, eng.Worktrees = tasks, f.watcher.Worktrees
	f.watcher.Engine = &eng

	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if len(tasks.held) != 1 || tasks.held[0] != 1 {
		t.Errorf("the scheduled task ran holding %v slot(s), want one", tasks.held)
	}
	if slots.held != 0 {
		t.Errorf("%d slot(s) still held", slots.held)
	}
}

// A machine with no slot free defers the scheduled task: it does not run,
// and it is not marked as fired, so the next tick asks again.
func TestAScheduledTaskWithNoSlotIsDeferredNotSkipped(t *testing.T) {
	f := newFixture(t)
	f.alreadyWatching(t)
	f.watcher.Pipeline = scheduledPipeline(t)
	sched := &alwaysDue{}
	f.watcher.Schedule = sched
	slots := &fakeSlots{free: 0}
	f.watcher.Admission.Slots = slots
	tasks := &slotTasks{slots: slots}
	eng := *f.watcher.Engine
	eng.Tasks, eng.Worktrees = tasks, f.watcher.Worktrees
	f.watcher.Engine = &eng

	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if len(tasks.held) != 0 {
		t.Errorf("the scheduled task ran on a full machine")
	}
	if len(sched.fired) != 0 {
		t.Errorf("marked %v as fired though it never ran: the next tick would skip it for a day", sched.fired)
	}
}

// Review of #250: a job deferred because docker is not answering says
// nothing about the machine's slots or load. A scheduled task that needs no
// docker still runs.
func TestAJobDeferredForDockerDoesNotDeferTheScheduledTasks(t *testing.T) {
	f := newFixture(t)
	p, err := config.Parse(strings.NewReader(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove, publish]
publish:
  - image: ghcr.io/klarlabs-studio/kiln
watch:
  remote: origin
  ref: main
tasks:
  nightly:
    on: [schedule]
    every: 24h
    run: "true"
`))
	if err != nil {
		t.Fatal(err)
	}
	f.watcher.Pipeline = p
	f.watcher.Health = &stubHealth{docker: errors.New("Docker Desktop is unable to start")}
	sched := &alwaysDue{}
	f.watcher.Schedule = sched
	slots := &fakeSlots{free: 1}
	f.watcher.Admission.Slots = slots
	tasks := &slotTasks{slots: slots}
	eng := *f.watcher.Engine
	eng.Tasks, eng.Worktrees = tasks, f.watcher.Worktrees
	f.watcher.Engine = &eng

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deferred) != 1 {
		t.Fatalf("deferred %d job(s), want the one needing docker", len(res.Deferred))
	}
	if len(tasks.held) != 1 {
		t.Errorf("the scheduled task did not run: a docker deferral was taken for a busy machine")
	}
}
