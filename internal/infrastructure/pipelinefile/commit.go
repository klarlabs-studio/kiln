package pipelinefile

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// AtCommit reads `.kiln.yaml` out of a commit, not out of a working tree:
// the pipeline that governs a build is the one at the SHA being built.
type AtCommit struct {
	Runner execx.Runner
}

// PipelineAt implements ports.CommitPipeline.
func (a AtCommit) PipelineAt(ctx context.Context, repoDir, sha string) (config.Pipeline, error) {
	where := sha + ":" + config.FileName
	// Does the file exist at the commit? cat-file -e answers without printing
	// it, and tells "absent" apart from "unreadable repository" by its exit.
	if _, err := a.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"cat-file", "-e", where}, Dir: repoDir,
	}); err != nil {
		return config.Pipeline{}, fmt.Errorf("%w at %s", config.ErrNotFound, where)
	}
	res, err := a.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"show", where}, Dir: repoDir,
	})
	if err != nil {
		return config.Pipeline{}, fmt.Errorf("read %s: %w", where, err)
	}
	p, err := config.Parse(bytes.NewReader([]byte(res.Stdout)))
	if err != nil {
		return config.Pipeline{}, fmt.Errorf("%s: %w", strings.TrimSpace(where), err)
	}
	return p, nil
}
