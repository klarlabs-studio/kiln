package pipelinefile

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// Checkout is the box's own checkout, read when a run starts (#218).
// It only reads: kiln never moves a box checkout (ADR 0009).
type Checkout struct {
	Runner execx.Runner
	// Path is a pipeline file the operator named (--pipeline). Empty reads
	// the checkout's `.kiln.yaml`.
	Path string
	// Remote is the watched remote as boot pinned it: OnRef and Behind ask
	// it for the branch's tip (#220).
	Remote remoteref.Remote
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
	if c.Path != "" {
		// A file the operator named is not the checkout's file at any
		// commit, so it names none.
		source := c.Path
		if abs, err := filepath.Abs(c.Path); err == nil {
			source = abs
		}
		return ports.CheckoutPipeline{Pipeline: p, Source: source}, nil
	}
	// HEAD is for the log; a checkout whose HEAD cannot be read still has
	// a pipeline.
	head, _ := c.git(ctx, repoDir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	// Uncommitted or untracked: either way not the file at HEAD.
	status, err := c.git(ctx, repoDir, "status", "--porcelain", "--untracked-files=all", "--", config.FileName)
	dirty := err == nil && status != ""
	return ports.CheckoutPipeline{Pipeline: p, Head: head, Source: repoDir, Dirty: dirty}, nil
}

// FirstParentDepth bounds how far back on the watched ref's first-parent
// history OnRef looks. A push run starts after its tip may have moved on,
// by a few commits on a busy branch; a thousand is far past any queue.
const FirstParentDepth = 1000

// OnRef implements ports.BoxCheckout: is sha a commit the watched ref was
// itself moved to? An ancestor check would also accept every commit a merge
// brought in from its side, a fork's included.
func (c Checkout) OnRef(ctx context.Context, repoDir, remote, branch, sha string) (bool, error) {
	tip, err := c.tracking(ctx, repoDir, remote, branch)
	if err != nil {
		return false, err
	}
	want, err := c.git(ctx, repoDir, "rev-parse", "--verify", "--quiet", sha+"^{commit}")
	if err != nil {
		// Not a commit this checkout holds, so not on its ref.
		return false, nil
	}
	out, err := c.git(ctx, repoDir, "rev-list", "--first-parent",
		"--max-count="+strconv.Itoa(FirstParentDepth), tip)
	if err != nil {
		return false, fmt.Errorf("list the first-parent history of %s: %w", tip, err)
	}
	for _, line := range strings.Split(out, "\n") {
		if line == want {
			return true, nil
		}
	}
	return false, nil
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

// tracking is the commit the remote's watched branch names, asked of the
// remote now, and held by this checkout. Not refs/remotes/<remote>/<branch>:
// an untrusted run in a worktree of the clone can rewrite it, and OnRef
// decides whether a commit's own pipeline governs a trusted run (#220). A
// remote that cannot be asked answers nothing, and the caller then runs the
// checkout's pipeline (ADR 0009).
func (c Checkout) tracking(ctx context.Context, repoDir, remote, branch string) (string, error) {
	ref := "refs/heads/" + branch
	tip, found, err := c.Remote.Tip(ctx, remote, ref)
	switch {
	case err != nil:
		return "", err
	case !found:
		return "", fmt.Errorf("%s has no %s", remote, ref)
	}
	if _, err := c.git(ctx, repoDir, "rev-parse", "--verify", "--quiet", tip+"^{commit}"); err != nil {
		return "", fmt.Errorf("%s's %s (%s) is not fetched in this checkout: %w", remote, ref, tip, err)
	}
	return tip, nil
}

// Tip is the watched branch's tip at the pinned remote, once this checkout
// has fetched it: the commit Behind counts to.
func (c Checkout) Tip(ctx context.Context, repoDir, remote, branch string) (string, error) {
	return c.tracking(ctx, repoDir, remote, branch)
}

// Distance counts the commits HEAD has that to lacks (ahead) and the ones to
// has that HEAD lacks (behind).
func (c Checkout) Distance(ctx context.Context, repoDir, to string) (ahead, behind int, err error) {
	out, err := c.git(ctx, repoDir, "rev-list", "--left-right", "--count", "HEAD..."+to)
	if err != nil {
		return 0, 0, fmt.Errorf("count HEAD...%s: %w", to, err)
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("count HEAD...%s: %q is not two counts", to, out)
	}
	if ahead, err = strconv.Atoi(f[0]); err == nil {
		behind, err = strconv.Atoi(f[1])
	}
	if err != nil {
		return 0, 0, fmt.Errorf("count HEAD...%s: %q is not two counts", to, out)
	}
	return ahead, behind, nil
}

// RemoteURL is the pinned remote's URL, as boot pinned it.
func (c Checkout) RemoteURL() string { return c.Remote.URL }

func (c Checkout) git(ctx context.Context, dir string, args ...string) (string, error) {
	res, err := c.Runner.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir})
	return strings.TrimSpace(res.Stdout), err
}
