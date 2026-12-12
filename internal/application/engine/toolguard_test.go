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

// tools records what the engine asked of the tool guard.
type tools struct {
	watched, verified, finished int
	untrustedHead               []bool
	planted                     []string
	verifyErr                   error
}

func (g *tools) Watch(_ context.Context, _ string, untrustedHead bool) (ports.ToolWatch, error) {
	g.watched++
	g.untrustedHead = append(g.untrustedHead, untrustedHead)
	return g, nil
}

func (g *tools) Verify(context.Context) error {
	g.verified++
	return g.verifyErr
}

func (g *tools) Finish() ([]string, error) {
	g.finished++
	return g.planted, nil
}

var errPlanted = fmt.Errorf("%w: /Users/box/.local/bin/git", ports.ErrToolTampered)

func TestAnUntrustedRunIsWatchedForPlantedBinaries(t *testing.T) {
	h := newHarness(t)
	g := &tools{}
	h.engine.ToolGuard = g

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if g.watched != 1 || g.finished != 1 || g.verified != 0 {
		t.Errorf("tool guard = %+v, want one watch, finished", g)
	}
	if r.Phase != run.PhaseSucceeded {
		t.Errorf("phase = %s", r.Phase)
	}
}

// #167: the gate passed, but it dropped a binary where a trusted run
// would execute it. The run fails, names it, and says it was not undone.
func TestAnUntrustedRunThatPlantedABinaryFails(t *testing.T) {
	h := newHarness(t)
	h.engine.ToolGuard = &tools{planted: []string{"/Users/box/.local/bin/git"}}
	h.engine.GitGuard = &guard{}

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head"))
	if !errors.Is(err, ports.ErrToolTampered) {
		t.Fatalf("err = %v, want ErrToolTampered", err)
	}
	if r.Phase == run.PhaseSucceeded {
		t.Error("a run that planted a binary succeeded")
	}
	if got := err.Error(); !strings.Contains(got, "/Users/box/.local/bin/git") || !strings.Contains(got, "not restored") {
		t.Errorf("err = %q, want the binary named and not restored", got)
	}
}

func TestATrustedRunVerifiesToolsBeforeAnything(t *testing.T) {
	h := newHarness(t)
	g := &tools{}
	h.engine.ToolGuard = g
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if g.verified != 1 || g.watched != 0 {
		t.Errorf("tool guard = %+v, want one verify and no watch", g)
	}

	h = newHarness(t)
	git := &guard{}
	h.engine.ToolGuard = &tools{verifyErr: errPlanted}
	h.engine.GitGuard = git
	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if !errors.Is(err, ports.ErrToolTampered) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if h.proved != 0 || h.published != 0 {
		t.Errorf("a refused trusted run still proved %d and published %d", h.proved, h.published)
	}
}

func TestAScheduledRunVerifiesToolsFirst(t *testing.T) {
	h := newHarness(t)
	h.engine.Worktrees = inPlace{}
	rec := &recordingTasks{}
	h.engine.Tasks = rec
	h.engine.ToolGuard = &tools{verifyErr: errPlanted}

	r := req(t, isolation.EventPush, false, "refs/heads/main")
	r.Dir = t.TempDir()
	_, err := h.engine.RunScheduled(t.Context(), r, []config.NamedTask{{Name: "nightly", Task: config.Task{Run: "true"}}})
	if !errors.Is(err, ports.ErrToolTampered) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if len(rec.runs) != 0 {
		t.Errorf("tasks ran after the refusal: %d", len(rec.runs))
	}
}

// Only a fork's head is untrusted beyond its run: a same-repo pull request's
// author can push to the repository anyway, so its watch ends with it.
func TestOnlyAForkHeadIsWatchedBeyondItsRun(t *testing.T) {
	h := newHarness(t)
	g := &tools{}
	h.engine.ToolGuard = g
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head")); err != nil {
		t.Fatalf("fork: %v", err)
	}
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/2/head")); err != nil {
		t.Fatalf("same repo: %v", err)
	}
	if len(g.untrustedHead) != 2 || !g.untrustedHead[0] || g.untrustedHead[1] {
		t.Errorf("untrustedHead = %v, want [true false]", g.untrustedHead)
	}
}
