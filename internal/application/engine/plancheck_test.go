package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// planChecks records what the engine asked to have checked.
type planChecks struct {
	err       error
	asked     int
	dir, sha  string
	artifacts []config.Artifact
}

func (p *planChecks) CheckPlan(_ context.Context, dir, sha string, artifacts []config.Artifact) error {
	p.asked++
	p.dir, p.sha, p.artifacts = dir, sha, artifacts
	return p.err
}

// twoImages is the run's plan with a second image, built from a
// Dockerfile of its own.
func twoImages(t *testing.T, r Request) Request {
	t.Helper()
	second := r.Pipeline.Publish[0]
	second.Image = "ghcr.io/example/migrate"
	second.Dockerfile = "Dockerfile.migrate"
	r.Pipeline.Publish = append(r.Pipeline.Publish, second)
	return r
}

// The whole plan is checked before the first image is published (#374):
// every artifact the event publishes, at the run's commit, in its clone.
// A plan that cannot finish publishes nothing, and the run says why.
func TestAPlanThatCannotFinishPublishesNothing(t *testing.T) {
	h := newHarness(t)
	check := &planChecks{err: errors.New("image ghcr.io/example/migrate: dockerfile Dockerfile.migrate is not in the commit's tree")}
	h.engine.PlanCheck = check
	rq := twoImages(t, req(t, isolation.EventPush, false, "refs/heads/main"))

	r, err := h.engine.Execute(t.Context(), rq)
	if err == nil || !strings.Contains(err.Error(), "Dockerfile.migrate") {
		t.Fatalf("err = %v, want the missing Dockerfile named", err)
	}
	if h.published != 0 {
		t.Errorf("published %d images, want none", h.published)
	}
	if r.Phase != run.PhaseFailed {
		t.Errorf("Phase = %s, want failed", r.Phase)
	}
	if check.asked != 1 || check.sha != sha || check.dir != rq.Dir || len(check.artifacts) != 2 {
		t.Errorf("checked %d times, sha %q dir %q, %d artifacts; want once, the run's commit and clone, both images",
			check.asked, check.sha, check.dir, len(check.artifacts))
	}
	if c, _ := h.checks.Conclusions(ports.NamePublish); c != ports.ConclusionFailure {
		t.Errorf("publish check concluded %q, want failure", c)
	}
}

// A plan that can finish publishes as before, and a run that publishes
// nothing is not checked.
func TestAPlanThatCanFinishPublishes(t *testing.T) {
	h := newHarness(t)
	check := &planChecks{}
	h.engine.PlanCheck = check

	if _, err := h.engine.Execute(t.Context(), twoImages(t, req(t, isolation.EventPush, false, "refs/heads/main"))); err != nil {
		t.Fatal(err)
	}
	if check.asked != 1 || h.published != 2 {
		t.Errorf("checked %d times, published %d; want 1 and 2", check.asked, h.published)
	}

	check.asked = 0
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/7/head")); err != nil {
		t.Fatal(err)
	}
	if check.asked != 0 {
		t.Errorf("a run that publishes nothing was checked %d times", check.asked)
	}
}
