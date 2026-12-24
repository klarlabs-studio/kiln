package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

const tagRef = "refs/tags/v1.0.0"

// A tag run follows the box checkout's plan (ADR 0005, ADR 0009). When the
// tagged commit carries another plan, the run is refused before anything is
// proved or published, and the error names each difference and the
// checkout (#374): a release built from a lagging checkout's plan published
// part of a version and then failed on a Dockerfile the commit no longer had.
func TestATagWhoseCommitCarriesAnotherPlanIsRefused(t *testing.T) {
	h, _, commit, _ := watchedRefHarness(t)

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef))
	if err == nil {
		t.Fatal("a tag ran under the checkout's plan while its commit carries another")
	}
	if len(commit.asked) != 1 || commit.asked[0] != sha {
		t.Errorf("asked the commits %v for their plan, want the tagged %s", commit.asked, sha)
	}
	for _, want := range []string{
		"publish: image " + image + " only in the checkout's plan",
		"publish: image ghcr.io/example/from-commit only in the commit's plan",
		"box checkout at " + checkoutHead,
		tagRef,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q:\n%v", want, err)
		}
	}
	if h.proved != 0 || h.published != 0 {
		t.Errorf("proved %d, published %d, want nothing run", h.proved, h.published)
	}
}

// The same plan at both ends: the tag runs, under the checkout's plan as
// before, and says it compared them.
func TestATagWhoseCommitCarriesTheSamePlanRuns(t *testing.T) {
	h, box, commit, log := watchedRefHarness(t)
	commit.pipeline = box.pipeline
	commit.pipeline.Watch.Ref = "elsewhere" // the box's watch block is never compared

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef)); err != nil {
		t.Fatal(err)
	}
	line := governed(t, log)
	if line.kv["from"] != "box checkout at "+checkoutHead {
		t.Errorf("pipeline from %q, want the box checkout", line.kv["from"])
	}
	if !strings.Contains(line.kv["why"], "the same plan") {
		t.Errorf("why %q does not say the tagged commit's plan was compared", line.kv["why"])
	}
}

// A tagged commit with no .kiln.yaml has nothing to compare: the checkout's
// plan governs, as before, and the log says so. A commit whose file kiln
// cannot read is refused: nobody can tell whether the plans agree.
func TestATagWhoseCommitHasNoPlanOrABrokenOne(t *testing.T) {
	t.Run("none", func(t *testing.T) {
		h, _, commit, log := watchedRefHarness(t)
		commit.err = fmt.Errorf("%w at %s:.kiln.yaml", config.ErrNotFound, sha)

		if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef)); err != nil {
			t.Fatal(err)
		}
		if len(log.find("the tagged commit carries no .kiln.yaml to compare with the box checkout's")) != 1 {
			t.Error("a tag whose commit has no plan ran without saying nothing was compared")
		}
	})
	t.Run("broken", func(t *testing.T) {
		h, _, commit, _ := watchedRefHarness(t)
		commit.err = errors.New("apiVersion: unsupported")

		_, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef))
		if err == nil || !strings.Contains(err.Error(), "apiVersion: unsupported") {
			t.Fatalf("err = %v, want the commit's broken plan named", err)
		}
		if h.proved != 0 {
			t.Errorf("proved %d, want nothing run", h.proved)
		}
	})
}

// A box pinned to its checkout (KILN_PIPELINE_FROM=operator) has said its
// checkout's plan governs every run: a tag there is not compared.
func TestAPinnedBoxDoesNotCompareATagsPlan(t *testing.T) {
	h, _, commit, _ := watchedRefHarness(t)
	h.engine.PipelineFrom = PipelineFromCheckout

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef)); err != nil {
		t.Fatal(err)
	}
	if len(commit.asked) != 0 {
		t.Errorf("a pinned box asked the tagged commit for its plan")
	}
}
