package provenance

import (
	"context"
	"errors"
	"fmt"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
)

var _ ports.DefaultBranchStatusConfig = DefaultBranchStatus{}

// defaultBranch is the remote's default branch, as its HEAD names it.
const defaultBranch = "HEAD"

// DefaultBranchStatus reads warden's status setting where `warden status
// publish` reads it (#200, warden ADR 0015 §2.6): the remote default
// branch's current tip, as the pinned remote names it now, read
// hash-verified (gitobj, #241). Never the commit's own config, which a pull
// request from a fork can set to the name of another required check, and
// never the clone's refs, which an untrusted run can write.
type DefaultBranchStatus struct {
	Runner execx.Runner
	Remote WatchedRemote
}

// DefaultBranchStatusContext implements ports.DefaultBranchStatusConfig.
// A tip the clone does not hold yet is fetched from the pinned URL first.
func (d DefaultBranchStatus) DefaultBranchStatusContext(ctx context.Context, repoDir, remote string) (ports.DefaultBranchStatus, error) {
	if d.Remote == nil {
		return ports.DefaultBranchStatus{}, errors.New("no remote is pinned to name the default branch's tip")
	}
	tip, found, err := d.Remote.Tip(ctx, remote, defaultBranch)
	switch {
	case err != nil:
		return ports.DefaultBranchStatus{}, fmt.Errorf("cannot ask %s for its default branch: %w", remote, err)
	case !found:
		return ports.DefaultBranchStatus{}, fmt.Errorf("%s names no default branch", remote)
	case !isFullSHA(tip):
		return ports.DefaultBranchStatus{}, fmt.Errorf("%s names %q for its default branch, not a full commit id", remote, tip)
	}
	store := gitobj.Store{Runner: d.Runner, Dir: repoDir}
	if _, _, err := store.Commit(ctx, tip); err != nil {
		// Not here yet, most likely: main moved since the last fetch.
		if ferr := d.Remote.Fetch(ctx, repoDir, remote, defaultBranch); ferr != nil {
			return ports.DefaultBranchStatus{}, fmt.Errorf("the default branch's tip %s is not in the clone, and fetching it failed: %w",
				shortSHA(tip), ferr)
		}
	}
	body, found, err := wardenConfigAt(ctx, store, tip)
	if err != nil {
		return ports.DefaultBranchStatus{}, fmt.Errorf("cannot read the default branch's tip %s verified: %w", shortSHA(tip), err)
	}
	if !found {
		return ports.DefaultBranchStatus{Tip: tip, Context: defaultStatusContext}, nil
	}
	statusContext, on, err := statusSetting(body, "the default branch's")
	if err != nil {
		return ports.DefaultBranchStatus{}, err
	}
	return ports.DefaultBranchStatus{Tip: tip, Context: statusContext, On: on}, nil
}
