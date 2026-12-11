package pipelinefile

import (
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// The commit's own .kiln.yaml, not the working tree's and not a later
// commit's: the pipeline that governs a build is the one at the SHA built.
func TestAtCommitReadsThePipelineAtThatCommit(t *testing.T) {
	repo := gittest.New(t)
	first := repo.Commit("first", config.FileName, minimal)
	repo.Commit("second", config.FileName, strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "example/later"))
	repo.Write(config.FileName, strings.ReplaceAll(minimal, "klarlabs-studio/kiln", "example/dirty"))

	p, err := AtCommit{Runner: execx.NewSystem()}.PipelineAt(t.Context(), repo.Dir, first)
	if err != nil {
		t.Fatalf("PipelineAt: %v", err)
	}
	if got := p.Publish[0].Image; got != "ghcr.io/klarlabs-studio/kiln" {
		t.Errorf("image %q, want the first commit's", got)
	}
}

func TestAtCommitWithoutAPipelineIsNotFound(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", "app.txt", "one\n")

	_, err := AtCommit{Runner: execx.NewSystem()}.PipelineAt(t.Context(), repo.Dir, sha)
	if !errors.Is(err, config.ErrNotFound) {
		t.Errorf("err = %v, want config.ErrNotFound", err)
	}
}

func TestAtCommitRefusesAMalformedPipeline(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", config.FileName, "apiVersion: nope\n")

	if _, err := (AtCommit{Runner: execx.NewSystem()}).PipelineAt(t.Context(), repo.Dir, sha); err == nil {
		t.Error("a malformed pipeline loaded")
	}
}
