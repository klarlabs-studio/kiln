package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// commitPipelines is the opted-in source: the pipeline as the commit has it.
type commitPipelines struct {
	pipeline config.Pipeline
	err      error
	asked    []string
}

func (c *commitPipelines) PipelineAt(_ context.Context, _, sha string) (config.Pipeline, error) {
	c.asked = append(c.asked, sha)
	return c.pipeline, c.err
}

func commitPipeline(t *testing.T, img string) config.Pipeline {
	t.Helper()
	p, err := config.Parse(strings.NewReader(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove, publish]
prove: {from: warden}
publish:
  - kind: image
    image: ` + img + `
    tags: [sha, latest]
`))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The default authority for .kiln.yaml is the box's checkout: with no
// commit source configured, the engine runs the pipeline it was handed.
func TestTheBoxPipelineIsTheDefault(t *testing.T) {
	h := newHarness(t)
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if h.lastPub.Artifact.Image != image {
		t.Errorf("published %q, want the box pipeline's %q", h.lastPub.Artifact.Image, image)
	}
}

// Opted in, a trusted run takes the pipeline from the commit being built.
func TestAnOptedInBoxRunsTheCommitsPipeline(t *testing.T) {
	h := newHarness(t)
	src := &commitPipelines{pipeline: commitPipeline(t, "ghcr.io/example/from-commit")}
	h.engine.CommitPipeline = src
	h.engine.PipelineFrom = PipelineFromCommit

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if len(src.asked) != 1 || src.asked[0] != sha {
		t.Errorf("asked for %v, want the commit being built", src.asked)
	}
	if h.lastPub.Artifact.Image != "ghcr.io/example/from-commit" {
		t.Errorf("published %q, want the commit pipeline's image", h.lastPub.Artifact.Image)
	}
}

// A fork's head never supplies the pipeline, opted in or not.
func TestAForkNeverSuppliesThePipeline(t *testing.T) {
	h := newHarness(t)
	src := &commitPipelines{pipeline: commitPipeline(t, "ghcr.io/example/from-fork")}
	h.engine.CommitPipeline = src
	h.engine.PipelineFrom = PipelineFromCommit

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/7/head")); err != nil {
		t.Fatal(err)
	}
	if len(src.asked) != 0 {
		t.Errorf("a fork's commit was asked for its pipeline: %v", src.asked)
	}
}

// A commit whose pipeline cannot be read fails the run. Falling back to the
// box's file would build under rules the operator opted out of, silently.
func TestAnUnreadableCommitPipelineFailsTheRun(t *testing.T) {
	h := newHarness(t)
	h.engine.CommitPipeline = &commitPipelines{err: errors.New("no .kiln.yaml at abc")}
	h.engine.PipelineFrom = PipelineFromCommit

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err == nil {
		t.Fatal("ran without a pipeline")
	}
	if h.proved != 0 || h.published != 0 {
		t.Errorf("proved %d, published %d; want nothing run", h.proved, h.published)
	}
	if r.Phase != run.PhaseFailed {
		t.Errorf("phase %s, want failed", r.Phase)
	}
}
