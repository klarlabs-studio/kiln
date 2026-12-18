package watch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// staleFixture is a box watching main with pull request 9 open: a tick
// discovers the branch and the pull request, in that order.
func staleFixture(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	f.alreadyWatching(t)
	f.watcher.Pipeline.Watch.Forks = config.ForksAll
	pr := f.upstream.Commit("pull request work", "pr.txt", "x\n")
	f.upstream.Git("update-ref", "refs/pull/9/head", pr)
	f.upstream.Git("reset", "-q", "--hard", "HEAD~1")
	f.upstream.Commit("main moves", "app.txt", "two\n")
	return f, pr
}

// movePull pushes a new head to pull request 9 on the remote.
func movePull(t *testing.T, f *fixture) {
	t.Helper()
	old := f.upstream.Git("rev-parse", "refs/pull/9/head")
	tree := f.upstream.Git("rev-parse", "HEAD^{tree}")
	moved := f.upstream.Git("commit-tree", tree, "-p", old, "-m", "pull request moved on")
	f.upstream.Git("update-ref", "refs/pull/9/head", moved)
}

// #245: pull request 9's head moved while its job waited behind another
// build. The job still built the old head and held the only slot for a whole
// run whose result counts for nothing. It asks the remote before it starts:
// a head that moved is not built, and its slot goes to the next job.
func TestAPullRequestHeadThatMovedWhileItWaitedIsNotBuilt(t *testing.T) {
	f, pr := staleFixture(t)
	slots := &fakeSlots{free: 1}
	f.watcher.Admission.Slots = slots
	var proved []string
	eng := *f.watcher.Engine
	eng.Prover = ports.ProveFunc(func(_ context.Context, req ports.ProveRequest) error {
		proved = append(proved, req.SHA)
		if len(proved) == 1 {
			movePull(t, f) // while main builds, the pull request moves on
		}
		return nil
	})
	f.watcher.Engine = &eng

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, sha := range proved {
		if sha == pr {
			t.Fatalf("built pull request 9 at %s, a head the remote had already moved past", run.ShortSHA(pr))
		}
	}
	if len(res.Superseded) != 1 || res.Superseded[0].SHA != pr {
		t.Errorf("superseded %+v, want pull request 9's old head", res.Superseded)
	}
	if slots.held != 0 {
		t.Errorf("%d slot(s) still held", slots.held)
	}
}

// A head that moves while its run is building cancels the run at the next
// check, frees the slot, and is recorded as superseded, not as the commit's
// failure.
func TestAPullRequestHeadThatMovesDuringItsRunCancelsIt(t *testing.T) {
	f, pr := staleFixture(t)
	slots := &fakeSlots{free: 1}
	f.watcher.Admission.Slots = slots
	f.watcher.HeadCheck = 20 * time.Millisecond
	cancelled := false
	eng := *f.watcher.Engine
	eng.Prover = ports.ProveFunc(func(ctx context.Context, req ports.ProveRequest) error {
		if req.SHA != pr {
			return nil
		}
		movePull(t, f)
		select {
		case <-ctx.Done():
			cancelled = true
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return errors.New("the run was not cancelled")
		}
	})
	f.watcher.Engine = &eng

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !cancelled {
		t.Fatal("the run of a head that moved went on")
	}
	if slots.held != 0 {
		t.Errorf("%d slot(s) still held", slots.held)
	}
	if len(res.Superseded) != 1 || res.Superseded[0].SHA != pr {
		t.Errorf("superseded %+v, want pull request 9's old head", res.Superseded)
	}
	runs, err := f.store.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if r.SHA == pr && (r.Cause != run.CauseSuperseded || r.Phase != run.PhaseFailed) {
			t.Errorf("the cancelled run is recorded as %s/%s, want failed/superseded", r.Phase, r.Cause)
		}
	}
}

// moveMain pushes a commit to the remote's main that the clone has not
// fetched.
func moveMain(t *testing.T, f *fixture) {
	t.Helper()
	f.upstream.Commit("main moves again", "later.txt", "three\n")
}

// Review of #247, 1: the head check asked for the whole branch listing,
// which fails while the remote's main is a commit the clone has not
// fetched: after any push to main the checks failed open, and a stale pull
// request head was built exactly when it moved. Only the pull request's own
// ref is asked, which needs no local commit.
func TestAHeadThatMovedIsSeenWhileMainMovesToo(t *testing.T) {
	f, pr := staleFixture(t)
	f.watcher.Admission.Slots = &fakeSlots{free: 1}
	var proved []string
	eng := *f.watcher.Engine
	eng.Prover = ports.ProveFunc(func(_ context.Context, req ports.ProveRequest) error {
		proved = append(proved, req.SHA)
		if len(proved) == 1 {
			moveMain(t, f)
			movePull(t, f)
		}
		return nil
	})
	f.watcher.Engine = &eng

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, sha := range proved {
		if sha == pr {
			t.Fatalf("built a stale pull request head: main moved, and the check failed open")
		}
	}
	if len(res.Superseded) != 1 {
		t.Errorf("superseded %d, executed %d; want the stale head superseded", len(res.Superseded), len(res.Executed))
	}
}

// Review of #247, 2 and 3: a run is relabelled superseded only when the head
// check actually cancelled it. A run that finished (passed, its note maybe
// on the remote) as the check fired keeps its record; and a run whose error
// is the git or tool guard's tamper finding is never relabelled, or a pull
// request author could hide tampering by pushing again.
func TestOnlyARunTheHeadCheckCancelledIsRelabelled(t *testing.T) {
	for name, tc := range map[string]struct {
		result  error
		wantErr error
	}{
		"a run that passed as the head moved": {nil, nil},
		"a run the git guard caught":          {ports.ErrGitTampered, ports.ErrGitTampered},
	} {
		t.Run(name, func(t *testing.T) {
			f, pr := staleFixture(t)
			f.watcher.Admission.Slots = &fakeSlots{free: 1}
			f.watcher.HeadCheck = 10 * time.Millisecond
			eng := *f.watcher.Engine
			eng.Prover = ports.ProveFunc(func(ctx context.Context, req ports.ProveRequest) error {
				if req.SHA != pr {
					return nil
				}
				movePull(t, f)
				// Let the head check fire and cancel while the run is
				// finishing; the run ignores the cancellation.
				time.Sleep(100 * time.Millisecond)
				return tc.result
			})
			f.watcher.Engine = &eng

			if _, err := f.watcher.Once(t.Context(), false); err != nil {
				t.Fatal(err)
			}
			runs, _ := f.store.List()
			for _, r := range runs {
				if r.SHA != pr {
					continue
				}
				if r.Cause == run.CauseSuperseded {
					t.Errorf("relabelled superseded: phase %s, error %q", r.Phase, r.Error)
				}
				if tc.wantErr != nil && !strings.Contains(r.Error, tc.wantErr.Error()) {
					t.Errorf("error %q lost the tamper finding %q", r.Error, tc.wantErr)
				}
			}
		})
	}
}

// Review of #247 (second round): the tamper guard, branch by branch. A run
// cancelled for a moved head that the git or tool guard also caught keeps
// its finding, whether the finding is in the error the engine returned
// (joined with the cancellation) or only in the run's recorded error.
func TestATamperFindingIsNeverRelabelledSuperseded(t *testing.T) {
	moved, cancel := context.WithCancelCause(context.Background())
	cancel(errHeadMoved)
	w := &Watcher{}
	failed := func(msg string) *run.Run { return &run.Run{Phase: run.PhaseFailed, Error: msg} }

	for name, tc := range map[string]struct {
		outcome Outcome
		relabel bool
	}{
		"cancelled and git-tampered, in the error": {
			Outcome{Run: failed(""), Err: errors.Join(context.Canceled, ports.ErrGitTampered)}, false,
		},
		"cancelled and tool-tampered, in the error": {
			Outcome{Run: failed(""), Err: errors.Join(context.Canceled, ports.ErrToolTampered)}, false,
		},
		"cancelled, git-tampered only in the run's record": {
			Outcome{Run: failed("checkout: " + ports.ErrGitTampered.Error()), Err: context.Canceled}, false,
		},
		"cancelled, tool-tampered only in the run's record": {
			Outcome{Run: failed("gate: " + ports.ErrToolTampered.Error()), Err: context.Canceled}, false,
		},
		"cancelled, nothing else": {
			Outcome{Run: failed("context canceled"), Err: context.Canceled}, true,
		},
	} {
		if got := w.cancelledForHead(t.Context(), moved, tc.outcome); got != tc.relabel {
			t.Errorf("%s: relabelled %v, want %v", name, got, tc.relabel)
		}
	}
}
