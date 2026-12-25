package engine

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/isolation"
)

const tagRef = "refs/tags/v1.0.0"

// The rules for a release's plan are in tagownplan_test.go (ADR 0009,
// amended 2026-12-25): its own commit's plan on the watched branch, or no
// release.

// A box pinned to its checkout (KILN_PIPELINE_FROM=operator, or --pipeline)
// keeps the operator's plan for a tag: the operator owns the box and asked
// for it (decided 2026-12-25). It is not compared with the commit's. The log
// and the run's record say plainly that the operator's plan built the
// release, from which folder and at which commit, because an old folder
// builds an old plan.
func TestAPinnedBoxBuildsATagWithTheOperatorsPlanAndSaysSo(t *testing.T) {
	h, box, commit, log := watchedRefHarness(t)
	h.engine.PipelineFrom = PipelineFromCheckout
	box.source = "/boxes/app"

	got, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef))
	if err != nil {
		t.Fatal(err)
	}
	if len(commit.asked) != 0 {
		t.Errorf("a pinned box asked the tagged commit for its plan")
	}
	if h.lastPub.Artifact.Image != image {
		t.Errorf("published %q, want the operator's plan's %q", h.lastPub.Artifact.Image, image)
	}
	lines := log.find("RELEASE FROM THE OPERATOR'S PLAN: this tag is built with the box's own " +
		"pipeline file, not its commit's (KILN_PIPELINE_FROM=operator or --pipeline)")
	if len(lines) != 1 {
		t.Fatalf("%d warnings that the operator's plan built the release, want one", len(lines))
	}
	if w := lines[0]; w.level != "warn" || w.kv["folder"] != "/boxes/app" || w.kv["commit"] != checkoutHead || w.kv["ref"] != tagRef {
		t.Errorf("warning %v: want level warn, folder /boxes/app, commit %s, ref %s", w, checkoutHead, tagRef)
	}
	src := got.Pipeline
	if src == nil || !src.Operator || src.Folder != "/boxes/app" || src.Commit != checkoutHead {
		t.Fatalf("the run's record says %+v: want the operator's plan from /boxes/app at %s", src, checkoutHead)
	}
}

// Every run's record says which plan governed it; a tag on the branch names
// its own commit and is not marked as the operator's.
func TestTheRunRecordNamesThePlanThatGovernedIt(t *testing.T) {
	h, box, _, _ := watchedRefHarness(t)
	box.source = "/boxes/app"

	got, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef))
	if err != nil {
		t.Fatal(err)
	}
	src := got.Pipeline
	if src == nil || src.From != "commit "+sha || src.Operator || src.Why == "" {
		t.Fatalf("the run's record says %+v: want the tagged commit's plan, not the operator's", src)
	}
}

// A pinned box's push is the operator's plan as always: not a release, so
// no release warning and no operator mark.
func TestAPinnedBoxsPushIsNotMarkedAsAnOperatorRelease(t *testing.T) {
	h, box, _, log := watchedRefHarness(t)
	h.engine.PipelineFrom = PipelineFromCheckout
	box.source = "/boxes/app"

	got, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Pipeline == nil || got.Pipeline.Operator {
		t.Errorf("the push's record says %+v: want the checkout named, not marked as an operator release", got.Pipeline)
	}
	for _, l := range *log.lines {
		if strings.HasPrefix(l.msg, "RELEASE FROM THE OPERATOR'S PLAN") {
			t.Errorf("a push logged the release warning: %v", l)
		}
	}
}
