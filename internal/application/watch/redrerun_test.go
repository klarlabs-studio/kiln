package watch

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// line is the machine's queue as #412 asks it: how many places of other
// refs there are.
type line struct {
	others int
	err    error
	// withdrawn records the refs whose places were given up.
	withdrawn *[]string
}

func (l line) Others(context.Context, ports.QueueEntry) (int, error) { return l.others, l.err }

func (l line) Withdraw(_ context.Context, e ports.QueueEntry) error {
	if l.withdrawn != nil {
		*l.withdrawn = append(*l.withdrawn, e.Ref)
	}
	return nil
}

// fullSlots is a machine whose build slots are all held.
type fullSlots struct{ ports.BuildSlots }

func (fullSlots) Probe() error { return ports.ErrNoBuildSlot }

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
// never dropped; it runs once nobody waits. Off, this one waits all the
// same: it runs again only because kiln's inputs changed (#414).
func TestARedPullRequestIsRerunOnlyWhenNoOtherBuildWaits(t *testing.T) {
	for name, c := range map[string]struct {
		idle   bool
		others int
		runs   bool
	}{
		"others wait":                           {idle: true, others: 2, runs: false},
		"nobody waits":                          {idle: true, others: 0, runs: true},
		"the setting is off, the tools changed": {idle: false, others: 2, runs: false},
		"the setting is off, nobody waits":      {idle: false, others: 0, runs: true},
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

// What can't be told counts as busy: the rerun waits for the next tick,
// listed, never lost.
func TestAnUnknownOrFullMachineIsBusy(t *testing.T) {
	t.Run("the line can't be read", func(t *testing.T) {
		f, job := redPull(t)
		f.watcher.RerunRedWhenIdle, f.watcher.Line = true, line{err: errors.New("queue: permission denied")}
		res, _ := f.watcher.runJobs(t.Context(), []Job{job}, false)
		if len(res.Executed) != 0 || len(res.Waiting) != 1 || !res.Waiting[0].Idle {
			t.Errorf("%+v", res)
		}
	})
	t.Run("every build slot is held", func(t *testing.T) {
		f, job := redPull(t)
		f.watcher.RerunRedWhenIdle, f.watcher.Line = true, line{}
		f.watcher.Admission.Slots = fullSlots{}
		res, _ := f.watcher.runJobs(t.Context(), []Job{job}, false)
		if len(res.Executed) != 0 || len(res.Waiting) != 1 || !res.Waiting[0].Idle {
			t.Errorf("%+v", res)
		}
	})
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

// A held rerun is written where kiln status reads it, and the list is
// rewritten every tick, so a rerun that ran is no longer listed. Only a
// pull request ref and a full commit id are read back.
func TestAHeldRerunIsListedForKilnStatus(t *testing.T) {
	f, job := redPull(t)
	f.watcher.RerunRedWhenIdle, f.watcher.Line = true, line{others: 1}
	f.watcher.sayWaitingReruns(Result{Waiting: []Wait{{Job: job, Idle: true}, {Job: Job{Ref: "refs/pull/9/head", SHA: job.SHA}}}})
	got, ok := ReadWaitingReruns(f.watcher.Dir)
	if !ok || len(got.Reruns) != 1 || got.Reruns[0].Ref != job.Ref || got.Reruns[0].SHA != job.SHA {
		t.Fatalf("listed %+v", got)
	}
	f.watcher.sayWaitingReruns(Result{})
	if got, _ := ReadWaitingReruns(f.watcher.Dir); len(got.Reruns) != 0 {
		t.Errorf("a rerun that no longer waits is still listed: %+v", got)
	}

	planted := `{"reruns":[{"ref":"refs/pull/7/head\u001b[2J","sha":"` + job.SHA + `"},{"ref":"refs/heads/main","sha":"` + job.SHA + `"},{"ref":"refs/pull/8/head","sha":"x"}]}`
	if err := writeStateFile(filepath.Join(f.watcher.Dir, WaitingRerunsFile), []byte(planted)); err != nil {
		t.Fatal(err)
	}
	if got, _ := ReadWaitingReruns(f.watcher.Dir); len(got.Reruns) != 0 {
		t.Errorf("planted entries read back: %+v", got)
	}
}

// Switched off, the box forgets what it held: kiln status must not go on
// saying a rerun waits for an idle machine when nothing holds it.
func TestSwitchedOffTheHeldListIsForgotten(t *testing.T) {
	f, job := redPull(t)
	f.watcher.RerunRedWhenIdle, f.watcher.Line = true, line{others: 1}
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	f.watcher.sayWaitingReruns(Result{Waiting: []Wait{{Job: job, Idle: true}}})
	if got, _ := ReadWaitingReruns(f.watcher.Dir); len(got.Reruns) != 1 {
		t.Fatalf("on and held: listed %+v", got)
	}

	f.watcher.RerunRedWhenIdle = false
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if got, ok := ReadWaitingReruns(f.watcher.Dir); ok || len(got.Reruns) != 0 {
		t.Errorf("switched off, still listed: %+v (file there: %v)", got, ok)
	}
}

// A red head whose own trusted note stands in for its gate needs no slot:
// it runs on a busy machine, before the hold for an idle one (#412 review).
func TestARedHeadWithATrustedNoteRunsOnABusyMachine(t *testing.T) {
	f, pr, _, proved := slotlessFixture(t)
	red := run.New(pr, "refs/pull/9/head", "pull_request", false, f.watcher.Repo)
	red.Fail(errors.New("warden gate failed: step test failed"))
	red.Cause, red.Inputs = run.CauseCommit, "inputs-of-an-older-kiln"
	if err := f.store.Save(red); err != nil {
		t.Fatal(err)
	}
	f.watcher.RerunRedWhenIdle, f.watcher.Line = true, line{others: 2}
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	got := executedOf(res, pr)
	if got == nil || got.Err != nil || got.Run == nil || !got.Run.Skipped {
		t.Fatalf("pull request 9: %+v, want a skipped run; waiting: %+v", got, res.Waiting)
	}
	if *proved != 0 {
		t.Errorf("the gate ran %d time(s)", *proved)
	}
	for _, w := range res.Waiting {
		if w.Job.SHA == pr {
			t.Errorf("also held for an idle machine: %+v", w)
		}
	}
}

// A poll of the branch alone discovers no pull request: it neither writes
// nor removes the held list, whatever the setting (#412 review).
func TestABranchOnlyPollLeavesTheHeldList(t *testing.T) {
	for _, on := range []bool{true, false} {
		f, job := redPull(t)
		f.watcher.RerunRedWhenIdle, f.watcher.Line = true, line{others: 1}
		f.watcher.sayWaitingReruns(Result{Waiting: []Wait{{Job: job, Idle: true}}})
		f.watcher.BranchesOnly, f.watcher.RerunRedWhenIdle = true, on
		if _, err := f.watcher.Once(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		if got, ok := ReadWaitingReruns(f.watcher.Dir); !ok || len(got.Reruns) != 1 {
			t.Errorf("setting on=%v: a branch-only poll changed the held list: %+v (file there: %v)", on, got, ok)
		}
	}
}

// A tick that ends with an error keeps the last held list: a partial one
// would drop reruns the tick never got to.
func TestATickThatFailsKeepsTheHeldList(t *testing.T) {
	f, _ := redPull(t)
	f.watcher.RerunRedWhenIdle, f.watcher.Line = true, line{others: 2}
	other := Job{Ref: "refs/pull/8/head", SHA: strings.Repeat("8", 40)}
	f.watcher.sayWaitingReruns(Result{Waiting: []Wait{{Job: other, Idle: true}}})
	f.watcher.Admission.Slots = &fakeSlots{free: 1, failWith: errors.New("slot directory: permission denied")}
	if _, err := f.watcher.Once(t.Context(), false); err == nil {
		t.Fatal("the tick did not fail")
	}
	got, ok := ReadWaitingReruns(f.watcher.Dir)
	if !ok || len(got.Reruns) != 1 || got.Reruns[0].Ref != other.Ref {
		t.Errorf("after a failed tick: %+v (read %v), want the last list kept", got, ok)
	}
}

// cancellingLine is a queue that stops the tick while it is asked.
type cancellingLine struct{ cancel context.CancelFunc }

func (l cancellingLine) Others(ctx context.Context, _ ports.QueueEntry) (int, error) {
	l.cancel()
	return 0, ctx.Err()
}

func (cancellingLine) Withdraw(context.Context, ports.QueueEntry) error { return nil }

// A tick stopped while it asks the queue for a red head ends with that:
// not "busy", which would end the tick as if it had looked at every job,
// and Once then keeps the last held list (TestATickThatFailsKeepsTheHeldList).
func TestATickStoppedWhileHoldingEndsWithThat(t *testing.T) {
	f, job := redPull(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.watcher.RerunRedWhenIdle, f.watcher.Line = true, cancellingLine{cancel: cancel}
	res, err := f.watcher.runJobs(ctx, []Job{job}, false)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the tick stopped; result %+v", err, res)
	}
}
