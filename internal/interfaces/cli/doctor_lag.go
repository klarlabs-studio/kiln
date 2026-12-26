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
	// Tip asks the pinned remote for the branch's tip, once.
	Tip(ctx context.Context, repoDir, remote, branch string) (string, error)
	// Distance counts HEAD's commits to lacks, and to's HEAD lacks.
	Distance(ctx context.Context, repoDir, to string) (ahead, behind int, err error)
	// RemoteURL is the pinned remote's URL.
	RemoteURL() string
}

// checkCheckoutLag says how far the box checkout is from the branch its
// watch block names, at the pinned remote, and what its plan misses (#378).
// kiln never moves a checkout, and its .kiln.yaml still governs pull
// requests, scheduled tasks, tags and the watch settings, while a push to the
// watched branch follows its own commit's plan (ADR 0009). Doctor moves
// nothing; what it cannot ask is unknown, never level.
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
	ahead, behind, err := box.Distance(ctx, dir, tip)
	if err != nil {
		r.note("whether the box checkout lags %s cannot be told: %v", watched, err)
		return
	}
	if ahead == 0 && behind == 0 {
		r.ok("box checkout is level with %s", watched)
		return
	}
	var where, fix string
	switch {
	case ahead > 0 && behind > 0:
		where = fmt.Sprintf("box checkout has diverged from %s (%d commit%s ahead, %d behind); it cannot be fast-forwarded",
			watched, ahead, plural(ahead), behind)
	case ahead > 0:
		where = fmt.Sprintf("box checkout is %d commit%s ahead of %s, its plan may differ", ahead, plural(ahead), watched)
	default:
		where = fmt.Sprintf("box checkout is %d commit%s behind %s", behind, plural(behind), watched)
		// What is merged is what doctor looked at: the pinned URL and the
		// tip's full commit, never the clone's own remote, which a run can
		// rewrite.
		fix = fmt.Sprintf(" — fast-forward it: git -C %s fetch %s %s && git -C %s merge --ff-only %s",
			shellWord(dir), shellWord(withoutCredentials(box.RemoteURL())), shellWord("refs/heads/"+branch),
			shellWord(dir), shellWord(tip))
	}
	tipPlan, err := commits.PipelineAt(ctx, dir, tip)
	switch {
	case errors.Is(err, config.ErrNotFound):
		r.warn("%s; %s carries no %s, so the checkout's plan governs pushes too%s", where, watched, config.FileName, fix)
		return
	case err != nil:
		r.warn("%s; %s's plan cannot be read (%v)%s", where, watched, err, fix)
		return
	}
	diff := config.PlanDifferences(checkout.Pipeline, tipPlan)
	if len(diff) == 0 {
		r.warn("%s; its plan is the same%s", where, fix)
		return
	}
	r.warn("%s; the plans differ: %s; pull requests, scheduled tasks and tags follow the checkout's plan, "+
		"pushes to %s the branch's%s", where, strings.Join(diff, "; "), watched, fix)
}

// withoutCredentials is an http(s) remote URL with any user and password
// before its host removed, the rest as it was. Other URLs are as they are:
// an ssh user name is how the box connects, not a credential.
func withoutCredentials(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok || (scheme != "https" && scheme != "http") {
		return raw
	}
	host := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		host = rest[:i]
	}
	at := strings.LastIndex(host, "@")
	if at < 0 {
		return raw
	}
	return scheme + "://" + rest[at+1:]
}
