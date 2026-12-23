// Package refusal says on the forge that a box refuses to build (#351),
// on the commits it would have built.
package refusal

import (
	"context"
	"errors"
	"fmt"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/forge"
)

// Forge is what a refusing box asks to find those commits: the API only,
// never git, since the tools on the machine may be what changed.
type Forge interface {
	BranchHead(ctx context.Context, branch string) (string, error)
	ListOpenPulls(ctx context.Context) ([]forge.Pull, error)
	ForkApproved(ctx context.Context, number int, sha string) (bool, error)
}

// Report tells r on every commit the box would have built this tick: the
// watched branch's head and, unless the box builds branches only, the open
// pull requests' heads it admits, by the rules watch builds them by
// (drafts too; forks as watch.forks says). Tags are not told: nobody
// reviews a tag. One commit the forge refuses keeps no other from being
// told; the errors come back together.
func Report(ctx context.Context, f Forge, refusals ports.Refusals, p config.Pipeline, branchesOnly bool, r ports.Refusal) error {
	var errs []error
	tell := func(sha string) {
		if err := refusals.Refused(ctx, sha, r); err != nil {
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
		tell(head)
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
		tell(pull.HeadSHA)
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
