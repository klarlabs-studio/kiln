package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// PipelineSource is which runs follow the pipeline their own commit carries,
// instead of the box checkout's. It is the box operator's setting
// (KILN_PIPELINE_FROM), never a pipeline field: a pipeline that could
// switch on its own authority would decide it.
type PipelineSource int

const (
	// PipelineFromWatchedRef is the default (ADR 0009): a trusted push to
	// the watched ref, whose commit is on that ref's first-parent history
	// as fetched, follows its commit's pipeline (its watch: block aside).
	// Everything else follows the checkout's.
	PipelineFromWatchedRef PipelineSource = iota
	// PipelineFromCheckout pins every run to the checkout's pipeline
	// (KILN_PIPELINE_FROM=operator, or a pipeline named with --pipeline
	// on a box that did not set KILN_PIPELINE_FROM=commit).
	PipelineFromCheckout
	// PipelineFromCommit lets every run not from a fork follow its commit's
	// pipeline, and fails one whose commit has none (ADR 0005's opt-in).
	PipelineFromCommit
)

// governing is the pipeline a run follows and where it came from, for the
// one log line every run gets.
type governing struct {
	pipeline config.Pipeline
	from     string
	why      string
}

// pipelineFor is the pipeline that governs this run (ADR 0005, ADR 0009).
//
// The checkout is read now, when the run starts, not when the process did:
// a run that waited for a build slot builds under the file as it is (#218).
// Which branch is the watched one is the checkout's to say, never the
// commit's. Every run logs which pipeline governed it, and a checkout that
// lags the watched ref is reported, since everything but a push to that
// ref still follows it.
func (e *Engine) pipelineFor(ctx context.Context, req Request, log ports.Logger) (config.Pipeline, error) {
	box, err := e.checkout(ctx, req)
	if err != nil {
		return config.Pipeline{}, fmt.Errorf("the box checkout's pipeline: %w", err)
	}
	remote, branch := watched(box.Pipeline)
	e.reportLag(ctx, req, remote, branch, log)

	e.reportStaleWatch(req, box, log)

	g, err := e.choose(ctx, req, box, remote, branch, log)
	if err != nil {
		return config.Pipeline{}, err
	}
	// What the box watches is the box's, whichever file governs the run: a
	// commit's watch.remote would choose where its provenance note is
	// confirmed, and its watch.ref what the propose guard protects.
	g.pipeline.Watch = box.Pipeline.Watch
	log.Info("pipeline", "from", g.from, "why", g.why, "ref", req.Ref)
	return g.pipeline, nil
}

// reportStaleWatch warns when the checkout's watch settings, read now, are
// not the ones this process loaded at start. Discovery and admission go on
// using the copy from start until the process restarts; this run uses the
// current one.
func (e *Engine) reportStaleWatch(req Request, box ports.CheckoutPipeline, log ports.Logger) {
	if e.Checkout == nil || sameWatch(req.Pipeline.Watch, box.Pipeline.Watch) {
		return
	}
	log.Warn("the checkout's watch settings changed since this process started; "+
		"this run uses the current ones, discovery the old ones until kiln restarts",
		"now", describeWatch(box.Pipeline.Watch), "at_start", describeWatch(req.Pipeline.Watch))
}

func sameWatch(a, b config.Watch) bool {
	return describeWatch(a) == describeWatch(b)
}

func describeWatch(w config.Watch) string {
	flag := func(b *bool) string {
		if b == nil {
			return "default"
		}
		return fmt.Sprint(*b)
	}
	remote, branch := watched(config.Pipeline{Watch: w})
	return fmt.Sprintf("remote=%s ref=%s pull_requests=%s tags=%s superseded_tags=%t forks=%s",
		remote, branch, flag(w.PullRequests), flag(w.Tags), w.SupersededTags, w.Forks)
}

// checkout is the box checkout's pipeline as it is now. Without a Checkout
// the caller's copy stands in, with no HEAD to name.
func (e *Engine) checkout(ctx context.Context, req Request) (ports.CheckoutPipeline, error) {
	if e.Checkout == nil {
		return ports.CheckoutPipeline{Pipeline: req.Pipeline}, nil
	}
	return e.Checkout.Pipeline(ctx, req.Dir)
}

// choose applies the box's PipelineSource to one run.
func (e *Engine) choose(
	ctx context.Context, req Request, box ports.CheckoutPipeline, remote, branch string, log ports.Logger,
) (governing, error) {
	fromBox := func(why string) (governing, error) {
		return governing{pipeline: box.Pipeline, from: checkoutLabel(box), why: why}, nil
	}
	switch {
	case e.CommitPipeline == nil:
		return fromBox("this box reads no pipeline from commits")
	case e.PipelineFrom == PipelineFromCheckout:
		return fromBox("pinned to the box checkout (KILN_PIPELINE_FROM=operator, or --pipeline without KILN_PIPELINE_FROM=commit)")
	case req.Fork:
		return fromBox("a fork never supplies its own")
	case e.PipelineFrom == PipelineFromCommit:
		return e.optedIn(ctx, req, log)
	case req.Event == isolation.EventTag:
		return e.tagPlan(ctx, req, box, log)
	}
	if req.Event != isolation.EventPush || req.Ref != "refs/heads/"+branch {
		return fromBox("not a push to the watched ref " + remote + "/" + branch)
	}
	if !e.onWatchedRef(ctx, req, remote, branch, log) {
		return fromBox("the commit is not on " + remote + "/" + branch + " as fetched")
	}
	p, err := e.CommitPipeline.PipelineAt(ctx, req.Dir, req.SHA)
	switch {
	case errors.Is(err, config.ErrNotFound):
		return fromBox("the watched ref's commit carries no .kiln.yaml")
	case err != nil:
		// The authoritative file is broken. Building under older rules
		// would hide that, so the run fails and says why.
		return governing{}, fmt.Errorf("the pipeline of %s on the watched ref %s/%s: %w",
			run.ShortSHA(req.SHA), remote, branch, err)
	}
	return governing{pipeline: p, from: "commit " + req.SHA, why: "a trusted push to the watched ref " + remote + "/" + branch}, nil
}

// tagPlan is the checkout's plan for a tag, once the tagged commit's plan
// agrees with it (#374). A release built under a lagging checkout's plan
// publishes what both plans share and fails on what only the checkout's
// names, under a tag that already exists: so a tag whose commit carries
// another plan is refused before anything runs, each difference named. A
// commit with no .kiln.yaml has nothing to compare and the checkout's plan
// governs, as before; one whose file kiln cannot read is refused.
func (e *Engine) tagPlan(
	ctx context.Context, req Request, box ports.CheckoutPipeline, log ports.Logger,
) (governing, error) {
	label := checkoutLabel(box)
	p, err := e.CommitPipeline.PipelineAt(ctx, req.Dir, req.SHA)
	switch {
	case errors.Is(err, config.ErrNotFound):
		log.Warn("the tagged commit carries no .kiln.yaml to compare with the box checkout's",
			"ref", req.Ref, "governs", label)
		return governing{pipeline: box.Pipeline, from: label, why: "a tag; its commit carries no plan to compare"}, nil
	case err != nil:
		return governing{}, fmt.Errorf("the plan of %s's commit %s, to compare with the %s: %w",
			req.Ref, run.ShortSHA(req.SHA), label, err)
	}
	if diff := config.PlanDifferences(box.Pipeline, p); len(diff) > 0 {
		return governing{}, fmt.Errorf("%s: the tagged commit %s carries another plan than the %s, "+
			"which governs a tag (ADR 0009); nothing was built: %s. "+
			"Bring the box checkout to the plan the tag is to be built with, then run the tag again",
			req.Ref, run.ShortSHA(req.SHA), label, strings.Join(diff, "; "))
	}
	return governing{pipeline: box.Pipeline, from: label, why: "a tag whose commit carries the same plan"}, nil
}

// optedIn is ADR 0005's opt-in: the commit's pipeline, or a failed run.
func (e *Engine) optedIn(ctx context.Context, req Request, log ports.Logger) (governing, error) {
	p, err := e.CommitPipeline.PipelineAt(ctx, req.Dir, req.SHA)
	if err != nil {
		return governing{}, fmt.Errorf("KILN_PIPELINE_FROM=commit: the commit's pipeline: %w", err)
	}
	log.Warn("PIPELINE FROM THE COMMIT: this run follows the .kiln.yaml of the commit being built, "+
		"not the box's checkout (KILN_PIPELINE_FROM=commit)",
		"sha", req.SHA, "ref", req.Ref)
	return governing{pipeline: p, from: "commit " + req.SHA, why: "KILN_PIPELINE_FROM=commit"}, nil
}

// onWatchedRef reports whether the commit is on the watched ref's
// first-parent history as last fetched: a commit the branch itself moved
// to, not one that came in on the side of a merge. A caller asserting the
// ref is not enough; an answer kiln cannot get is a no.
func (e *Engine) onWatchedRef(ctx context.Context, req Request, remote, branch string, log ports.Logger) bool {
	if e.Checkout == nil {
		return false
	}
	on, err := e.Checkout.OnRef(ctx, req.Dir, remote, branch, req.SHA)
	if err != nil {
		log.Warn("cannot tell whether the commit is on the watched ref; the box checkout's pipeline governs",
			"watched", remote+"/"+branch, "err", err)
		return false
	}
	if !on {
		log.Warn("a push to the watched ref whose commit is not on it as fetched; the box checkout's pipeline governs",
			"watched", remote+"/"+branch)
	}
	return on
}

// reportLag warns when the checkout's HEAD is behind the watched ref.
// Nothing moves the checkout (ADR 0009), and the watch settings and every
// run but a push to the watched ref follow it.
func (e *Engine) reportLag(ctx context.Context, req Request, remote, branch string, log ports.Logger) {
	if e.Checkout == nil {
		return
	}
	n, err := e.Checkout.Behind(ctx, req.Dir, remote, branch)
	if err != nil {
		log.Debug("could not compare the box checkout with the watched ref", "watched", remote+"/"+branch, "err", err)
		return
	}
	if n > 0 {
		log.Warn("box checkout is behind the watched ref",
			"behind", n, "watched", remote+"/"+branch,
			"hint", "its .kiln.yaml governs pull requests, tags and the watch settings; "+
				"fast-forward the checkout to apply the watched ref's")
	}
}

// watched is the remote and branch the checkout's pipeline watches.
func watched(p config.Pipeline) (remote, branch string) {
	remote, branch = p.Watch.Remote, p.Watch.Ref
	if remote == "" {
		remote = "origin"
	}
	if branch == "" {
		branch = "main"
	}
	return remote, branch
}

// checkoutLabel names the checkout's pipeline for the log. A file with
// uncommitted edits is not the file at HEAD, and says so.
func checkoutLabel(box ports.CheckoutPipeline) string {
	label := "box checkout"
	if box.Head != "" {
		label += " at " + box.Head
	}
	if box.Dirty {
		label += "+dirty"
	}
	return label
}
