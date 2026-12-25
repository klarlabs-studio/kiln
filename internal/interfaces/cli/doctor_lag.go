package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
)

// lagChecker is what doctor asks a box checkout about its watched branch.
type lagChecker interface {
	Pipeline(ctx context.Context, repoDir string) (ports.CheckoutPipeline, error)
	Tip(ctx context.Context, repoDir, remote, branch string) (string, error)
	Behind(ctx context.Context, repoDir, remote, branch string) (int, error)
}

// checkCheckoutLag says how far the box checkout lags the branch its watch
// block names, at the pinned remote, and what its plan misses (#378). kiln
// never moves a checkout, and its .kiln.yaml still governs pull requests,
// scheduled tasks, tags and the watch settings, while a push to the watched
// branch follows its own commit's plan (ADR 0009): a lagging checkout
// builds the two under different plans. Doctor moves nothing; what it
// cannot ask is unknown, never level.
func (r *doctorReport) checkCheckoutLag(ctx context.Context, dir string, box lagChecker, commits ports.CommitPipeline) {
	checkout, err := box.Pipeline(ctx, dir)
	if err != nil {
		r.note("whether the box checkout lags its watched branch cannot be told: its %s cannot be read: %v", config.FileName, err)
		return
	}
	if checkout.Dirty {
		r.warn("box checkout's %s has uncommitted changes: runs that follow the checkout use them, not the file at HEAD",
			config.FileName)
	}
	remote, branch := checkout.Pipeline.Watch.Remote, checkout.Pipeline.Watch.Ref
	if remote == "" {
		remote = "origin"
	}
	if branch == "" {
		branch = "main"
	}
	watched := remote + "/" + branch
	tip, err := box.Tip(ctx, dir, remote, branch)
	if err != nil {
		r.note("whether the box checkout lags %s cannot be told: %v", watched, err)
		return
	}
	behind, err := box.Behind(ctx, dir, remote, branch)
	if err != nil {
		r.note("whether the box checkout lags %s cannot be told: %v", watched, err)
		return
	}
	if behind == 0 {
		r.ok("box checkout is level with %s", watched)
		return
	}
	lag := fmt.Sprintf("box checkout is %d commit%s behind %s", behind, plural(behind), watched)
	fix := fmt.Sprintf("fast-forward it: git -C %s fetch %s && git -C %s merge --ff-only %s",
		shellWord(dir), remote, shellWord(dir), watched)
	tipPlan, err := commits.PipelineAt(ctx, dir, tip)
	switch {
	case errors.Is(err, config.ErrNotFound):
		r.warn("%s; %s carries no %s, so the checkout's plan governs pushes too — %s", lag, watched, config.FileName, fix)
		return
	case err != nil:
		r.warn("%s; %s's plan cannot be read (%v) — %s", lag, watched, err, fix)
		return
	}
	diff := config.PlanDifferences(checkout.Pipeline, tipPlan)
	if len(diff) == 0 {
		r.warn("%s; its plan is the same — %s", lag, fix)
		return
	}
	r.warn("%s, and its plan differs: %s; pull requests, scheduled tasks and tags follow the checkout's plan, "+
		"pushes to %s the branch's — %s", lag, strings.Join(diff, "; "), watched, fix)
}
