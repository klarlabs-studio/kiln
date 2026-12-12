package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// guard records what the engine asked of it.
type guard struct {
	watched, cleaned, finished int
	changed                    []string
	cleanErr                   error
}

func (g *guard) Watch(context.Context, string) (ports.GitWatch, error) {
	g.watched++
	return g, nil
}

func (g *guard) Clean(context.Context, string) error {
	g.cleaned++
	return g.cleanErr
}

func (g *guard) Finish() ([]string, error) {
	g.finished++
	return g.changed, nil
}

func TestAnUntrustedRunIsWatchedAndFinished(t *testing.T) {
	h := newHarness(t)
	g := &guard{}
	h.engine.GitGuard = g

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if g.watched != 1 || g.finished != 1 || g.cleaned != 0 {
		t.Errorf("guard = %+v, want one watch, finished", g)
	}
	if r.Phase != run.PhaseSucceeded {
		t.Errorf("phase = %s", r.Phase)
	}
}

// The gate passed, but it left git configuration behind: the run fails and
// says which files, which the guard has already put back.
func TestAnUntrustedRunThatChangedGitConfigFails(t *testing.T) {
	h := newHarness(t)
	h.engine.GitGuard = &guard{changed: []string{"/box/.git/config"}}

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head"))
	if !errors.Is(err, ports.ErrGitTampered) {
		t.Fatalf("err = %v, want ErrGitTampered", err)
	}
	if r.Phase == run.PhaseSucceeded {
		t.Error("a run that planted git config succeeded")
	}
	if got := fmt.Sprint(err); !strings.Contains(got, "/box/.git/config") || !strings.Contains(got, "restored") {
		t.Errorf("err = %q, want the file named and restored", got)
	}
}

func TestATrustedRunChecksCleanBeforeAnything(t *testing.T) {
	h := newHarness(t)
	g := &guard{}
	h.engine.GitGuard = g

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if g.cleaned != 1 || g.watched != 0 {
		t.Errorf("guard = %+v, want one clean check and no watch", g)
	}

	h = newHarness(t)
	h.engine.GitGuard = &guard{cleanErr: fmt.Errorf("%w: /box/.git/config changed", ports.ErrGitTampered)}
	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if !errors.Is(err, ports.ErrGitTampered) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if h.proved != 0 || h.published != 0 {
		t.Errorf("a refused trusted run still proved %d and published %d", h.proved, h.published)
	}
}

// A scheduled tick can hold secrets (a task that opens a pull request), so
// it also refuses to start on git configuration an untrusted run left.
func TestAScheduledRunChecksCleanFirst(t *testing.T) {
	h := newHarness(t)
	h.engine.Worktrees = inPlace{}
	rec := &recordingTasks{}
	h.engine.Tasks = rec
	h.engine.GitGuard = &guard{cleanErr: fmt.Errorf("%w: /box/.git/config changed", ports.ErrGitTampered)}

	r := req(t, isolation.EventPush, false, "refs/heads/main")
	r.Dir = t.TempDir()
	_, err := h.engine.RunScheduled(t.Context(), r, []config.NamedTask{{Name: "nightly", Task: config.Task{Run: "true"}}})
	if !errors.Is(err, ports.ErrGitTampered) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if len(rec.runs) != 0 {
		t.Errorf("tasks ran after the refusal: %d", len(rec.runs))
	}
}
