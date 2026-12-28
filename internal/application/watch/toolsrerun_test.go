package watch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// turn is the boxes' tools-rerun turn: held by another box, or free, and
// how often it was taken and given back.
type turn struct {
	busy            bool
	taken, released int
}

func (t *turn) TryTake(string) (ports.BuildSlot, error) {
	if t.busy {
		return nil, ports.ErrNoBuildSlot
	}
	t.taken++
	return giveBack{t}, nil
}

type giveBack struct{ t *turn }

func (g giveBack) Release() error { g.t.released++; return nil }

// redMain is a box whose main is red on its own merits under the tools of
// an older kiln, so the next tick would build it again with no new commit.
func redMain(t *testing.T) (*fixture, Job) {
	t.Helper()
	f := newFixture(t)
	job := Job{SHA: head(t, f), Ref: "refs/heads/main", Event: isolation.EventPush, Label: "main"}
	r := run.New(job.SHA, job.Ref, "push", false, f.watcher.Repo)
	r.Fail(errors.New("warden gate failed: step test failed"))
	r.Cause, r.Inputs = run.CauseCommit, "inputs-of-an-older-kiln"
	if err := f.store.Save(r); err != nil {
		t.Fatal(err)
	}
	return f, job
}

// #414: a commit red on its own merits, run again only because kiln's
// tools changed, comes last on any ref, with no setting: while other builds
// wait it is listed as waiting for an idle machine.
func TestAToolsRerunWaitsForAnIdleMachine(t *testing.T) {
	f, job := redMain(t)
	f.watcher.Line = line{others: 2}
	f.watcher.ToolsTurn = &turn{}
	res, err := f.watcher.runJobs(t.Context(), []Job{job}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 0 || len(res.Waiting) != 1 || !res.Waiting[0].Idle {
		t.Errorf("a tools rerun ran on a busy machine: %+v", res)
	}
}

// One tools rerun at a time across the boxes: it takes the boxes' turn for
// its build and gives it back after; while another box holds the turn, it
// waits for the next tick, listed.
func TestAToolsRerunTakesTheBoxesTurn(t *testing.T) {
	t.Run("the turn is free", func(t *testing.T) {
		f, job := redMain(t)
		tt := &turn{}
		f.watcher.Line, f.watcher.ToolsTurn = line{}, tt
		res, err := f.watcher.runJobs(t.Context(), []Job{job}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Executed) != 1 || tt.taken != 1 || tt.released != 1 {
			t.Errorf("ran %d, turn taken %d, given back %d; want 1, 1, 1", len(res.Executed), tt.taken, tt.released)
		}
	})
	t.Run("another box holds it", func(t *testing.T) {
		f, job := redMain(t)
		f.watcher.Line, f.watcher.ToolsTurn = line{}, &turn{busy: true}
		res, err := f.watcher.runJobs(t.Context(), []Job{job}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Executed) != 0 || len(res.Waiting) != 1 || !res.Waiting[0].Idle {
			t.Errorf("ran past another box's tools rerun: %+v", res)
		}
	})
}

// A commit built for the first time takes no turn and waits for nobody.
func TestAFirstBuildIsNoToolsRerun(t *testing.T) {
	f := newFixture(t)
	job := Job{SHA: head(t, f), Ref: "refs/heads/main", Event: isolation.EventPush, Label: "main"}
	tt := &turn{busy: true}
	f.watcher.Line, f.watcher.ToolsTurn = line{others: 2}, tt
	res, err := f.watcher.runJobs(t.Context(), []Job{job}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || tt.taken != 0 {
		t.Errorf("a first build waited or took the turn: %+v, taken %d", res, tt.taken)
	}
}

// brokenTurn is a turn whose lock can't be opened at all.
type brokenTurn struct{}

func (brokenTurn) TryTake(string) (ports.BuildSlot, error) {
	return nil, errors.New("tools-rerun turn: open: permission denied")
}

// A turn that can't be taken for any other reason than another box holding
// it is said as the machine's failure; the rerun still waits, listed.
func TestATurnThatCantBeTakenIsSaid(t *testing.T) {
	f, job := redMain(t)
	var logs bytes.Buffer
	f.watcher.Log = obs.NewTo(&logs, "info")
	f.watcher.Line, f.watcher.ToolsTurn = line{}, brokenTurn{}
	res, err := f.watcher.runJobs(t.Context(), []Job{job}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 0 || len(res.Waiting) != 1 {
		t.Errorf("%+v, want the rerun waiting", res)
	}
	if !strings.Contains(logs.String(), "permission denied") || strings.Contains(logs.String(), "another box's to end") {
		t.Errorf("the failure is not said as one:\n%s", logs.String())
	}
}

// A held rerun gives up the place its ref kept in line, so two held reruns
// never hold each other back (#414).
func TestAHeldRerunGivesUpItsPlace(t *testing.T) {
	f, job := redMain(t)
	var withdrawn []string
	f.watcher.Line, f.watcher.ToolsTurn = line{others: 1, withdrawn: &withdrawn}, &turn{}
	if _, err := f.watcher.runJobs(t.Context(), []Job{job}, false); err != nil {
		t.Fatal(err)
	}
	if len(withdrawn) != 1 || withdrawn[0] != job.Ref {
		t.Errorf("gave up %v, want %s's place", withdrawn, job.Ref)
	}
}

// The held list is kiln status's for pull requests: a held push or tag
// isn't written into it.
func TestOnlyPullRequestsGoIntoTheHeldList(t *testing.T) {
	f := newFixture(t)
	sha := head(t, f)
	f.watcher.sayWaitingReruns(Result{Waiting: []Wait{
		{Job: Job{SHA: sha, Ref: "refs/heads/main"}, Idle: true},
		{Job: Job{SHA: sha, Ref: "refs/tags/v1.0.0"}, Idle: true},
		{Job: Job{SHA: sha, Ref: "refs/pull/7/head"}, Idle: true},
	}})
	raw, err := os.ReadFile(filepath.Join(f.watcher.Dir, WaitingRerunsFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "refs/heads/") || strings.Contains(string(raw), "refs/tags/") || !strings.Contains(string(raw), "refs/pull/7/head") {
		t.Errorf("held list: %s", raw)
	}
}

// Fresh work found in the same tick goes before a rerun that comes last:
// the rerun runs after it, whatever the order the tick found them in.
func TestARerunGoesAfterTheTicksFreshWork(t *testing.T) {
	f, rerun := redMain(t)
	fresh := Job{SHA: f.local.Commit("a change", "change.txt", "new\n"), Ref: "refs/pull/9/head",
		Event: isolation.EventPullRequest, Label: "PR #9"}
	f.watcher.Line, f.watcher.ToolsTurn = line{}, &turn{}
	res, err := f.watcher.runJobs(t.Context(), []Job{rerun, fresh}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 2 || res.Executed[0].Job.Ref != fresh.Ref {
		t.Errorf("ran %+v, want the fresh pull request first", res.Executed)
	}
}

// stoppingLine stops the tick while a held rerun gives up its place.
type stoppingLine struct {
	line
	cancel context.CancelFunc
}

func (l stoppingLine) Withdraw(context.Context, ports.QueueEntry) error {
	l.cancel()
	return context.Canceled
}

// A tick stopped while a held rerun gives up its place ends with that.
func TestAStopWhileWithdrawingEndsTheTick(t *testing.T) {
	f, job := redMain(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.watcher.Line, f.watcher.ToolsTurn = stoppingLine{line: line{others: 1}, cancel: cancel}, &turn{}
	if _, err := f.watcher.runJobs(ctx, []Job{job}, false); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v, want the stop", err)
	}
}

// An operator's retry keeps its place: a person asked, so it is no rerun
// that comes last.
func TestARequestedRetryIsNotSentLast(t *testing.T) {
	f, rerun := redMain(t)
	fresh := Job{SHA: f.local.Commit("a change", "change.txt", "new\n"), Ref: "refs/pull/9/head",
		Event: isolation.EventPullRequest, Label: "PR #9"}
	f.watcher.Line, f.watcher.ToolsTurn = line{}, &turn{}
	f.watcher.Retries = &requests{pending: []run.RetryRequest{{ID: "r1", Repository: f.watcher.Repo, Commit: rerun.SHA}}}
	res, err := f.watcher.runJobs(t.Context(), []Job{rerun, fresh}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 2 || res.Executed[0].Job.Ref != rerun.Ref {
		t.Errorf("ran %+v, want the requested retry first", res.Executed)
	}
}

// With KILN_RERUN_RED=idle too, a red pull request a person asked to
// retry keeps its place.
func TestARequestedRedPullRequestIsNotSentLast(t *testing.T) {
	f, rerun := redPull(t)
	fresh := Job{SHA: f.local.Commit("a change", "change.txt", "new\n"), Ref: "refs/pull/9/head",
		Event: isolation.EventPullRequest, Label: "PR #9"}
	f.watcher.RerunRedWhenIdle, f.watcher.Line, f.watcher.ToolsTurn = true, line{}, &turn{}
	f.watcher.Retries = &requests{pending: []run.RetryRequest{{ID: "r1", Repository: f.watcher.Repo, Commit: rerun.SHA}}}
	res, err := f.watcher.runJobs(t.Context(), []Job{rerun, fresh}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 2 || res.Executed[0].Job.Ref != rerun.Ref {
		t.Errorf("ran %+v, want the requested retry first", res.Executed)
	}
}
