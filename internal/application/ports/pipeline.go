package ports

import (
	"context"

	"go.klarlabs.de/kiln/internal/domain/config"
)

// CommitPipeline reads `.kiln.yaml` as a commit has it.
//
// The box's checkout is the authority for the pipeline (ADR 0005), except
// for a trusted push to the watched ref, which runs its own commit's
// (ADR 0009). A box whose operator opted in with KILN_PIPELINE_FROM=commit
// lets every commit not from a fork supply it. A commit without one
// answers config.ErrNotFound.
type CommitPipeline interface {
	PipelineAt(ctx context.Context, repoDir, sha string) (config.Pipeline, error)
}

// CheckoutPipeline is the box's checkout as a run starts: the pipeline it
// holds and the commit it is at.
type CheckoutPipeline struct {
	Pipeline config.Pipeline
	// Head is the checkout's HEAD. Empty when it could not be read, which
	// is not a reason to fail a run: the pipeline is still the checkout's.
	Head string
	// Source is where the plan was read: the checkout's folder, or the
	// file the operator named with --pipeline.
	Source string
	// Dirty is a pipeline file with uncommitted edits: what governs the
	// run is then not the file at Head.
	Dirty bool
}

// BoxCheckout is the box's own checkout, read when a run starts rather
// than when the process started (#218): a run that waited for a build slot
// must not build under a file the operator has since changed.
type BoxCheckout interface {
	// Pipeline reads the checkout's `.kiln.yaml` (or the file the operator
	// named) now. A missing file is config.Default(), not an error.
	Pipeline(ctx context.Context, repoDir string) (CheckoutPipeline, error)
	// OnRef reports whether sha is on the first-parent history of the
	// remote-tracking ref refs/remotes/<remote>/<branch> as last fetched,
	// within a bounded depth. A commit merged in from a side branch is an
	// ancestor of the ref without ever having been its tip, and is not on
	// it.
	OnRef(ctx context.Context, repoDir, remote, branch, sha string) (bool, error)
	// Behind counts the commits on refs/remotes/<remote>/<branch> that the
	// checkout's HEAD does not have.
	Behind(ctx context.Context, repoDir, remote, branch string) (int, error)
}
