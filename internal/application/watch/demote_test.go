package watch

import (
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

func failRun(t *testing.T, s ports.Ledger, job Job, cause run.Cause, at time.Time) {
	t.Helper()
	r := run.New(job.SHA, job.Ref, job.Event.String(), job.Fork, "o/r")
	r.Fail(errors.New("failed"))
	r.Cause = cause
	r.StartedAt, r.FinishedAt = at.Add(-time.Minute), at
	if err := s.Save(r); err != nil {
		t.Fatal(err)
	}
}

// #203: a pull request head whose runs keep failing for the box's reasons
// was re-proved hourly at the priority of fresh work. From its second such
// failure it asks for its place behind every fresh pull request. The default
// branch and tags are never demoted: they are what ships.
func TestAHeadThatKeepsFailingAsksForAPlaceBehindFreshWork(t *testing.T) {
	pr := Job{SHA: "aaa", Ref: "refs/pull/1/head", Event: isolation.EventPullRequest, Label: "PR #1"}
	main := Job{SHA: "bbb", Ref: "refs/heads/main", Event: isolation.EventPush, Label: "main"}
	at := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)

	s := store.NewMemory()
	w := &Watcher{Store: s, Dir: t.TempDir(), Repo: "o/r", Log: nil}
	if got := w.queueEntry(t.Context(), pr).Priority; got != ports.PriorityChange {
		t.Errorf("a fresh head asks for %d, want PriorityChange", got)
	}
	failRun(t, s, pr, run.CauseEnvironment, at)
	if got := w.queueEntry(t.Context(), pr).Priority; got != ports.PriorityChange {
		t.Errorf("after one failure: %d, want PriorityChange", got)
	}
	failRun(t, s, pr, run.CauseEnvironment, at.Add(time.Hour))
	if got := w.queueEntry(t.Context(), pr).Priority; got != ports.PriorityRetry {
		t.Errorf("after two failures: %d, want PriorityRetry", got)
	}

	failRun(t, s, main, run.CauseCommit, at)
	failRun(t, s, main, run.CauseCommit, at.Add(time.Hour))
	failRun(t, s, main, run.CauseCommit, at.Add(2*time.Hour))
	if got := w.queueEntry(t.Context(), main).Priority; got != ports.PriorityTrunk {
		t.Errorf("a failing default branch asks for %d, want PriorityTrunk", got)
	}
}

// Review of #248: only the box's reasons demote a head. A commit its gate
// rejected waits for a change to its inputs or a day (settled), so it is not
// re-proved hourly; a superseded run says nothing about the commit (#245).
func TestOnlyTheBoxsFailuresDemoteAHead(t *testing.T) {
	at := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	for name, cause := range map[string]run.Cause{
		"the commit's own failures": run.CauseCommit,
		"superseded runs":           run.Cause("superseded"),
	} {
		t.Run(name, func(t *testing.T) {
			pr := Job{SHA: "aaa", Ref: "refs/pull/1/head", Event: isolation.EventPullRequest, Label: "PR #1"}
			s := store.NewMemory()
			w := &Watcher{Store: s, Dir: t.TempDir(), Repo: "o/r"}
			failRun(t, s, pr, cause, at)
			failRun(t, s, pr, cause, at.Add(time.Hour))
			failRun(t, s, pr, cause, at.Add(2*time.Hour))
			if got := w.queueEntry(t.Context(), pr).Priority; got != ports.PriorityChange {
				t.Errorf("after three such failures: %d, want PriorityChange", got)
			}
		})
	}
}
