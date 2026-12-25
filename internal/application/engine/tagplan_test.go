package engine

import (
	"testing"

	"go.klarlabs.de/kiln/internal/domain/isolation"
)

const tagRef = "refs/tags/v1.0.0"

// The rules for a release's plan are in tagownplan_test.go (ADR 0009,
// amended 2026-12-25): its own commit's plan on the watched branch, or no
// release.

// A box pinned to its checkout (KILN_PIPELINE_FROM=operator) has said its
// checkout's plan governs every run, a tag's included. Open with the owner:
// whether that pin still holds for releases since the amendment.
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
