package engine

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// ADR 0009, amended 2026-12-25 (#374 point 1): a release uses the build
// plan of its own commit, only when that commit is on the watched branch's
// first-parent history at the remote. Otherwise there is no release, and
// never a fallback to the box checkout's plan.

// On the branch, with a checkout plan that differs: the commit's plan
// governs, the checkout's is not used and not compared.
func TestATagOnTheWatchedBranchRunsItsCommitsPlan(t *testing.T) {
	h, box, commit, log := watchedRefHarness(t)

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef)); err != nil {
		t.Fatalf("a tag on the watched branch was refused: %v", err)
	}
	if len(commit.asked) != 1 || commit.asked[0] != sha {
		t.Errorf("asked the commits %v for their plan, want the tagged %s", commit.asked, sha)
	}
	if h.lastPub.Artifact.Image != "ghcr.io/example/from-commit" {
		t.Errorf("published %q, want the tagged commit's image, not the checkout's", h.lastPub.Artifact.Image)
	}
	if line := governed(t, log); line.kv["from"] != "commit "+sha {
		t.Errorf("pipeline from %q, want %q", line.kv["from"], "commit "+sha)
	}
	if len(box.asked) == 0 || box.asked[0] != "origin/main" {
		t.Errorf("asked about %v, want the watched branch origin/main first", box.asked)
	}
}

// Not on the branch's first-parent history (a commit never merged, or one
// a merge brought in from its side): no release, nothing built, the
// checkout's plan not used either.
func TestATagNotOnTheWatchedBranchIsNotReleased(t *testing.T) {
	h, box, commit, _ := watchedRefHarness(t)
	box.onRef = false

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef))
	if err == nil {
		t.Fatal("a tag whose commit is not on the watched branch was released")
	}
	for _, want := range []string{tagRef, "origin/main", "first-parent", "no release"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q:\n%v", want, err)
		}
	}
	if h.proved != 0 || h.published != 0 {
		t.Errorf("proved %d, published %d, want nothing run", h.proved, h.published)
	}
	if len(commit.asked) != 0 {
		t.Errorf("read the plan of %v, a commit that may not govern", commit.asked)
	}
}

// The remote cannot be reached, so whether the commit is on the branch
// cannot be told: no release, and the reason is named.
func TestATagWhoseBranchCannotBeAskedIsNotReleased(t *testing.T) {
	h, box, _, _ := watchedRefHarness(t)
	box.onRefErr = errors.New("ls-remote: could not read from remote repository")

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef))
	if err == nil {
		t.Fatal("a tag was released though the watched branch could not be asked")
	}
	for _, want := range []string{"could not read from remote repository", "origin/main", "no release"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q:\n%v", want, err)
		}
	}
	if h.proved != 0 || h.published != 0 {
		t.Errorf("proved %d, published %d, want nothing run", h.proved, h.published)
	}
}

// A box that reads no plans from commits cannot tell either: no release.
func TestATagOnABoxWithoutTheBranchCheckIsNotReleased(t *testing.T) {
	h, box, commit, _ := watchedRefHarness(t)
	commit.pipeline = box.pipeline // same plans: today's rule would release it
	h.engine.Checkout = nil

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef)); err == nil {
		t.Fatal("a tag was released though nothing could check its branch")
	}
	if h.proved != 0 || h.published != 0 {
		t.Errorf("proved %d, published %d, want nothing run", h.proved, h.published)
	}
}

// A tagged commit with no .kiln.yaml names nothing to build: no release.
// One whose file is broken is refused, as before.
func TestATagWhoseCommitHasNoPlanIsNotReleased(t *testing.T) {
	for name, cerr := range map[string]error{
		"none":   fmt.Errorf("%w at %s:.kiln.yaml", config.ErrNotFound, sha),
		"broken": errors.New("apiVersion: unsupported"),
	} {
		t.Run(name, func(t *testing.T) {
			h, _, commit, _ := watchedRefHarness(t)
			commit.err = cerr
			_, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef))
			if err == nil {
				t.Fatal("released without the commit's plan")
			}
			if h.proved != 0 || h.published != 0 {
				t.Errorf("proved %d, published %d, want nothing run", h.proved, h.published)
			}
			want := map[string]string{"none": "carries no .kiln.yaml", "broken": "apiVersion: unsupported"}[name]
			if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "no release") {
				t.Errorf("the refusal does not say %q:\n%v", want, err)
			}
		})
	}
}

// A box that checks the branch but reads no commit plans cannot release.
func TestATagOnABoxThatReadsNoCommitPlansIsNotReleased(t *testing.T) {
	h, _, _, _ := watchedRefHarness(t)
	h.engine.CommitPipeline = nil

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef)); err == nil {
		t.Fatal("a tag was released on a box that reads no commit plans")
	}
	if h.proved != 0 || h.published != 0 {
		t.Errorf("proved %d, published %d, want nothing run", h.proved, h.published)
	}
}

// KILN_PIPELINE_FROM=commit does not let a release skip the branch check.
func TestTheCommitOptInDoesNotReleaseATagOffTheBranch(t *testing.T) {
	h, box, _, _ := watchedRefHarness(t)
	h.engine.PipelineFrom = PipelineFromCommit
	box.onRef = false

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventTag, false, tagRef)); err == nil {
		t.Fatal("KILN_PIPELINE_FROM=commit released a tag whose commit is not on the watched branch")
	}
	if h.published != 0 {
		t.Errorf("published %d, want nothing", h.published)
	}
}

// releasable puts the request's tag on the watched branch, its commit
// carrying the request's plan: what a release needs since ADR 0009's
// amendment. Called right before Execute, after the test shaped the plan.
func releasable(h *harness, r Request) {
	h.engine.Checkout = &boxCheckout{pipeline: r.Pipeline, head: checkoutHead, onRef: true}
	h.engine.CommitPipeline = &commitPipelines{pipeline: r.Pipeline}
}
