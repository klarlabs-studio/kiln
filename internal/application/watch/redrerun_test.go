package watch

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// line is the machine's queue as #412 asks it: how many places of other
// refs there are.
type line struct{ others int }

func (l line) Others(context.Context, ports.QueueEntry) (int, error) { return l.others, nil }

// redPull is a box whose pull request #7 head failed on its own merits
// under inputs the box no longer has, so the next tick would build it again
// with no new commit.
func redPull(t *testing.T) (*fixture, Job) {
	t.Helper()
	f := newFixture(t)
	job := Job{SHA: head(t, f), Ref: "refs/pull/7/head", Event: isolation.EventPullRequest, Label: "PR #7"}
	r := run.New(job.SHA, job.Ref, "pull_request", false, f.watcher.Repo)
	r.Fail(errors.New("warden gate failed: step test failed"))
	r.Cause, r.Inputs = run.CauseCommit, "inputs-of-an-older-kiln"
	if err := f.store.Save(r); err != nil {
		t.Fatal(err)
	}
	return f, job
}

// #412: with KILN_RERUN_RED=idle, such a rerun waits while other builds
// wait for the machine, and is listed as waiting for an idle machine,
// never dropped; it runs once nobody waits. Off, it runs as today.
func TestARedPullRequestIsRerunOnlyWhenNoOtherBuildWaits(t *testing.T) {
	for name, c := range map[string]struct {
		idle   bool
		others int
		runs   bool
	}{
		"others wait":        {idle: true, others: 2, runs: false},
		"nobody waits":       {idle: true, others: 0, runs: true},
		"the setting is off": {idle: false, others: 2, runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, job := redPull(t)
			f.watcher.RerunRedWhenIdle, f.watcher.Line = c.idle, line{others: c.others}
			res, err := f.watcher.runJobs(t.Context(), []Job{job}, false)
			if err != nil {
				t.Fatal(err)
			}
			if ran := len(res.Executed) == 1; ran != c.runs {
				t.Fatalf("ran = %v, want %v: %+v", ran, c.runs, res)
			}
			if !c.runs && (len(res.Waiting) != 1 || !res.Waiting[0].Idle) {
				t.Errorf("not listed as waiting for an idle machine: %+v", res.Waiting)
			}
		})
	}
}

// A new commit on the pull request, or a person asking, runs at once.
func TestANewHeadOrARequestRunsAtOnce(t *testing.T) {
	t.Run("a new head", func(t *testing.T) {
		f, job := redPull(t)
		f.watcher.RerunRedWhenIdle, f.watcher.Line = true, line{others: 3}
		// The new head, as the tick has fetched it into the box's clone.
		job.SHA = f.local.Commit("a fix", "fix.txt", "fixed\n")
		res, _ := f.watcher.runJobs(t.Context(), []Job{job}, false)
		if len(res.Executed) != 1 {
			t.Errorf("a new head waited: %+v", res)
		}
	})
	t.Run("a person asked", func(t *testing.T) {
		f, job := redPull(t)
		f.watcher.RerunRedWhenIdle, f.watcher.Line = true, line{others: 3}
		f.watcher.Retries = &requests{pending: []run.RetryRequest{{ID: "r1", Repository: f.watcher.Repo, Commit: job.SHA}}}
		res, _ := f.watcher.runJobs(t.Context(), []Job{job}, false)
		if len(res.Executed) != 1 {
			t.Errorf("a request waited: %+v", res)
		}
	})
}
