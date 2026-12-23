// Package refusal says on the forge that a box refuses to build (#351),
// on the commits it would have built.
package refusal

import (
	"context"
	"errors"
	"fmt"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/forge"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// Forge is what a refusing box asks to find those commits: the API only,
// never git, since the tools on the machine may be what changed.
type Forge interface {
	BranchHead(ctx context.Context, branch string) (string, error)
	ListOpenPulls(ctx context.Context) ([]forge.Pull, error)
	ForkApproved(ctx context.Context, number int, sha string) (bool, error)
}

// Box is what Report knows of the refusing box: its ledger, whose answers
// need no tool, and its prover's decision on which runs work in a
// repository of their own (ports.OwnRepositories).
type Box struct {
	Ledger ports.Ledger
	Own    ports.OwnRepositories
}

// Report tells r on the commits this tick would have built and that wait on
// the box (engine.AwaitsTheBox): the watched branch's head and, unless the
// box builds branches only, the open pull requests' heads it admits, by the
// rules watch builds them by (drafts too; forks as watch.forks says). A head
// already built, or that failed on its own merits, is not told: its own
// check stands. Tags are not told: nobody reviews a tag. Each commit says
// whether its own run would publish warden's status. One commit the forge
// refuses keeps no other from being told; the errors come back together.
func Report(ctx context.Context, f Forge, refusals ports.Refusals, box Box, p config.Pipeline, branchesOnly bool, r ports.Refusal) error {
	var errs []error
	tell := func(sha, ref string, event isolation.Event, fork bool) {
		if !engine.AwaitsTheBox(box.Ledger, sha, ref) {
			return
		}
		c := ports.RefusedCommit{SHA: sha, WardenStatus: engine.PostsWardenStatus(isolation.For(event, fork), box.Own)}
		if err := refusals.Refused(ctx, c, r); err != nil {
			errs = append(errs, err)
		}
	}
	branch := p.Watch.Ref
	if branch == "" {
		branch = "main"
	}
	if head, err := f.BranchHead(ctx, branch); err != nil {
		errs = append(errs, err)
	} else {
		tell(head, "refs/heads/"+branch, isolation.EventPush, false)
	}
	if branchesOnly || !p.WatchPullRequests() {
		return errors.Join(errs...)
	}
	pulls, err := f.ListOpenPulls(ctx)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("refusal: list the open pull requests: %w", err))...)
	}
	for _, pull := range pulls {
		if pull.Fork && !admitted(ctx, f, p, pull) {
			continue
		}
		tell(pull.HeadSHA, fmt.Sprintf("refs/pull/%d/head", pull.Number), isolation.EventPullRequest, pull.Fork)
	}
	return errors.Join(errs...)
}

// admitted is watch's fork admission: every fork, none, or the approved
// ones. A fork whose approval cannot be read is not built, so not told.
func admitted(ctx context.Context, f Forge, p config.Pipeline, pull forge.Pull) bool {
	switch p.ForkAdmission() {
	case config.ForksAll:
		return true
	case config.ForksOff:
		return false
	}
	ok, err := f.ForkApproved(ctx, pull.Number, pull.HeadSHA)
	return err == nil && ok
}
