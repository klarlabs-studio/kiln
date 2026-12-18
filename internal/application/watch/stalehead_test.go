package watch

import (
	"context"
	"errors"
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
