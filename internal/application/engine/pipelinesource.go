package engine

import (
	"context"
	"errors"
	"fmt"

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
	// operator marks a release built with the operator's own plan.
	operator bool
}

// pipelineFor is the pipeline that governs this run (ADR 0005, ADR 0009).
//
// The checkout is read now, when the run starts, not when the process did:
// a run that waited for a build slot builds under the file as it is (#218).
// Which branch is the watched one is the checkout's to say, never the
// commit's. Every run logs which pipeline governed it, and a checkout that
// lags the watched ref is reported, since everything but a push to that
// ref still follows it.
func (e *Engine) pipelineFor(
	ctx context.Context, req Request, log ports.Logger,
) (config.Pipeline, *run.PipelineSource, error) {
	box, err := e.checkout(ctx, req)
	if err != nil {
		return config.Pipeline{}, nil, fmt.Errorf("the box checkout's pipeline: %w", err)
	}
	remote, branch := watched(box.Pipeline)
	e.reportLag(ctx, req, remote, branch, log)

	e.reportStaleWatch(req, box, log)

	g, err := e.choose(ctx, req, box, remote, branch, log)
	if err != nil {
		return config.Pipeline{}, nil, err
	}
	// What the box watches is the box's, whichever file governs the run: a
	// commit's watch.remote would choose where its provenance note is
	// confirmed, and its watch.ref what the propose guard protects.
	g.pipeline.Watch = box.Pipeline.Watch
	log.Info("pipeline", "from", g.from, "why", g.why, "ref", req.Ref)
	src := &run.PipelineSource{From: g.from, Why: g.why}
	if g.operator {
		// The operator asked for this, and an old folder builds an old
		// plan: the release says whose plan it was and where it was read.
		src.Operator, src.Folder, src.Commit = true, box.Source, box.Head
		log.Warn("RELEASE FROM THE OPERATOR'S PLAN: this tag is built with the box's own pipeline file, "+
			"not its commit's (KILN_PIPELINE_FROM=operator or --pipeline)",
			"folder", box.Source, "commit", box.Head, "dirty", box.Dirty, "ref", req.Ref)
	}
	return g.pipeline, src, nil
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
	case e.PipelineFrom == PipelineFromCheckout:
		g, err := fromBox("pinned to the box checkout (KILN_PIPELINE_FROM=operator, or --pipeline without KILN_PIPELINE_FROM=commit)")
		// A tag keeps the operator's pin (decided 2026-12-25), and says so.
		g.operator = req.Event == isolation.EventTag
		return g, err
	case req.Fork:
		return fromBox("a fork never supplies its own")
	case req.Event == isolation.EventTag:
		// Before the opt-in and before a box that reads no commit plans:
		// a release has its own commit's plan or none (ADR 0009, amended).
		return e.tagPlan(ctx, req, remote, branch)
	case e.CommitPipeline == nil:
		return fromBox("this box reads no pipeline from commits")
	case e.PipelineFrom == PipelineFromCommit:
		return e.optedIn(ctx, req, log)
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

// tagPlan is a release's plan: its own commit's, when that commit is on
// the watched branch's first-parent history as the remote has it now (ADR
// 0009, amended 2026-12-25 by the owner, #374). Anything else is no
// release: a commit off the branch, a merged side branch's commit, a
// remote that cannot be asked, a box that cannot ask, a commit with no plan
// or a broken one. The box checkout's plan is never a release's: on a
// checkout behind the tag it published part of a version and then failed.
func (e *Engine) tagPlan(ctx context.Context, req Request, remote, branch string) (governing, error) {
	watched := remote + "/" + branch
	refuse := func(why string) (governing, error) {
		return governing{}, fmt.Errorf("%s: no release: %s. A release is built only from its own commit's "+
			".kiln.yaml, and only when that commit is on %s's first-parent history at the remote (ADR 0009); "+
			"nothing was built", req.Ref, why, watched)
	}
	if e.Checkout == nil || e.CommitPipeline == nil {
		return refuse("this box cannot check the tagged commit against " + watched)
	}
	on, err := e.Checkout.OnRef(ctx, req.Dir, remote, branch, req.SHA)
	switch {
	case err != nil:
		return refuse(fmt.Sprintf("whether %s is on %s cannot be told: %v", run.ShortSHA(req.SHA), watched, err))
	case !on:
		return refuse(fmt.Sprintf("%s is not on %s's first-parent history at the remote "+
			"(a commit never merged, or one a merge brought in from its side branch); merge it and tag the merge",
			run.ShortSHA(req.SHA), watched))
	}
	p, err := e.CommitPipeline.PipelineAt(ctx, req.Dir, req.SHA)
	switch {
	case errors.Is(err, config.ErrNotFound):
		return refuse(fmt.Sprintf("the tagged commit %s carries no .kiln.yaml", run.ShortSHA(req.SHA)))
	case err != nil:
		return refuse(fmt.Sprintf("the plan of the tagged commit %s: %v", run.ShortSHA(req.SHA), err))
	}
	return governing{pipeline: p, from: "commit " + req.SHA, why: "a release whose commit is on " + watched}, nil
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
