package pipelinefile

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
)

// AtCommit reads `.kiln.yaml` out of a commit, not out of a working tree:
// the pipeline that governs a build is the one at the SHA being built.
type AtCommit struct {
	Runner execx.Runner
}

// PipelineAt implements ports.CommitPipeline.
//
// The file is read through gitobj, which checks every object from the
// commit down to the blob against its id (#241): the clone is writable by
// untrusted runs, and the pipeline read here governs a trusted push, with
// its secrets. A substituted object is an error, never "absent", so the run
// fails rather than fall back to the box's pipeline.
func (a AtCommit) PipelineAt(ctx context.Context, repoDir, sha string) (config.Pipeline, error) {
	where := sha + ":" + config.FileName
	body, found, err := gitobj.Store{Runner: a.Runner, Dir: repoDir}.File(ctx, sha, config.FileName)
	switch {
	case err != nil:
		return config.Pipeline{}, fmt.Errorf("read %s: %w", where, err)
	case !found:
		return config.Pipeline{}, fmt.Errorf("%w at %s", config.ErrNotFound, where)
	}
	p, err := config.Parse(bytes.NewReader(body))
	if err != nil {
		return config.Pipeline{}, fmt.Errorf("%s: %w", strings.TrimSpace(where), err)
	}
	return p, nil
}
