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
	// the watched ref, whose commit is on that ref as fetched, follows its
	// commit's pipeline. Everything else follows the checkout's.
	PipelineFromWatchedRef PipelineSource = iota
	// PipelineFromCheckout pins every run to the checkout's pipeline
	// (KILN_PIPELINE_FROM=operator, or a pipeline named with --pipeline).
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

	g, err := e.choose(ctx, req, box, remote, branch, log)
	if err != nil {
		return config.Pipeline{}, err
	}
	log.Info("pipeline", "from", g.from, "why", g.why, "ref", req.Ref)
	return g.pipeline, nil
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
		return governing{pipeline: box.Pipeline, from: checkoutLabel(box.Head), why: why}, nil
	}
	switch {
	case e.CommitPipeline == nil:
		return fromBox("this box reads no pipeline from commits")
	case e.PipelineFrom == PipelineFromCheckout:
		return fromBox("pinned to the box checkout (KILN_PIPELINE_FROM=operator or --pipeline)")
	case req.Fork:
		return fromBox("a fork never supplies its own")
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

// onWatchedRef reports whether the commit is on the watched ref as last
// fetched. A caller asserting the ref is not enough; an answer kiln cannot
// get is a no.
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

func checkoutLabel(head string) string {
	if head == "" {
		return "box checkout"
	}
	return "box checkout at " + head
}
