package ports

import (
	"context"

	"go.klarlabs.de/kiln/internal/domain/config"
)

// CommitPipeline reads `.kiln.yaml` as a commit has it.
//
// The box's checkout is the authority for the pipeline (ADR 0005). A box
// whose operator opted in with KILN_PIPELINE_FROM=commit lets the commit
// being built supply it instead, for runs that are not from a fork. A
// commit without one answers config.ErrNotFound.
type CommitPipeline interface {
	PipelineAt(ctx context.Context, repoDir, sha string) (config.Pipeline, error)
}
