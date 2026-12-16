package pipelinefile

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// Checkout is the box's own checkout, read when a run starts (#218).
// It only reads: kiln never moves a box checkout (ADR 0009).
type Checkout struct {
	Runner execx.Runner
	// Path is a pipeline file the operator named (--pipeline). Empty reads
	// the checkout's `.kiln.yaml`.
	Path string
}

// Pipeline implements ports.BoxCheckout.
func (c Checkout) Pipeline(ctx context.Context, repoDir string) (ports.CheckoutPipeline, error) {
	var (
		p   config.Pipeline
		err error
	)
	if c.Path != "" {
		p, err = LoadFile(c.Path)
	} else {
		p, err = LoadDir(repoDir)
		if errors.Is(err, config.ErrNotFound) {
			err = nil
		}
	}
	if err != nil {
		return ports.CheckoutPipeline{}, err
	}
	// HEAD is for the log; a checkout whose HEAD cannot be read still has
	// a pipeline.
	head, _ := c.git(ctx, repoDir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	return ports.CheckoutPipeline{Pipeline: p, Head: head}, nil
}

// OnRef implements ports.BoxCheckout.
func (c Checkout) OnRef(ctx context.Context, repoDir, remote, branch, sha string) (bool, error) {
	tip, err := c.tracking(ctx, repoDir, remote, branch)
	if err != nil {
		return false, err
	}
	_, err = c.git(ctx, repoDir, "merge-base", "--is-ancestor", sha, tip)
	if code, ok := execx.ExitCode(err); ok && code == 1 {
		// Exit 1 is the answer "no", not a failure to answer.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("is %s on %s: %w", sha, tip, err)
	}
	return true, nil
}

// Behind implements ports.BoxCheckout.
func (c Checkout) Behind(ctx context.Context, repoDir, remote, branch string) (int, error) {
	tip, err := c.tracking(ctx, repoDir, remote, branch)
	if err != nil {
		return 0, err
	}
	out, err := c.git(ctx, repoDir, "rev-list", "--count", "HEAD.."+tip)
	if err != nil {
		return 0, fmt.Errorf("count HEAD..%s: %w", tip, err)
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		return 0, fmt.Errorf("count HEAD..%s: %q is not a count", tip, out)
	}
	return n, nil
}

// tracking is the remote-tracking ref of the watched branch, which must
// exist: a ref that was never fetched answers nothing.
func (c Checkout) tracking(ctx context.Context, repoDir, remote, branch string) (string, error) {
	ref := "refs/remotes/" + remote + "/" + branch
	if _, err := c.git(ctx, repoDir, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		return "", fmt.Errorf("%s is not fetched in this checkout: %w", ref, err)
	}
	return ref, nil
}

func (c Checkout) git(ctx context.Context, dir string, args ...string) (string, error) {
	res, err := c.Runner.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir})
	return strings.TrimSpace(res.Stdout), err
}
