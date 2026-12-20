package provenance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
)

// Basis is what a lending verify is pinned to (#269, warden#460), in place
// of the clone's refs, which an untrusted run can move.
type Basis struct {
	// Anchor is the watched branch's tip as the pinned remote names it now:
	// the reviewed commit warden judges reuse declarations against
	// (--trusted-anchor).
	Anchor string
	// PushBase is the commit's merge base with Anchor, read from verified
	// objects (--push-base, tree key only): what warden measures the push
	// diff from with kiln's --branch HEAD and honest refs. Empty when the
	// commit shares no history with the branch: warden then measures from
	// the empty tree, as the gate does.
	PushBase string
}

// WatchedRemote is the pinned remote (remoteref.Remote, as boot pins it):
// it names the watched branch's tip, and brings that commit into the clone
// when the clone does not hold it yet.
type WatchedRemote interface {
	RemoteTip
	Fetch(ctx context.Context, repoDir, name, ref string) error
}

// basisFunc computes the Basis of a verify of sha against branch on remote,
// with a push base when pushBase is set.
type basisFunc func(ctx context.Context, repoDir, sha, remote, branch string, pushBase bool) (Basis, error)

// watchedBasis is the Basis from the pinned remote and the clone's verified
// objects (gitobj, #241).
type watchedBasis struct {
	Runner execx.Runner
	Remote WatchedRemote
}

// maxAncestry bounds the histories read for a merge base. A longer one
// refuses: the gate runs.
const maxAncestry = 50000

func (w watchedBasis) of(ctx context.Context, repoDir, sha, remote, branch string, pushBase bool) (Basis, error) {
	if w.Remote == nil {
		return Basis{}, errors.New("no remote is pinned to name the watched branch's tip")
	}
	ref := branch
	if !strings.HasPrefix(ref, "refs/") {
		ref = "refs/heads/" + branch
	}
	tip, found, err := w.Remote.Tip(ctx, remote, ref)
	switch {
	case err != nil:
		return Basis{}, fmt.Errorf("cannot ask %s for %s: %w", remote, ref, err)
	case !found:
		return Basis{}, fmt.Errorf("%s has no %s", remote, ref)
	case !isFullSHA(tip):
		return Basis{}, fmt.Errorf("%s names %q for %s, not a full commit id", remote, tip, ref)
	}
	store := gitobj.Store{Runner: w.Runner, Dir: repoDir}
	if _, _, err := store.Commit(ctx, tip); err != nil {
		// Not here yet, most likely: the remote moved since the last fetch.
		if ferr := w.Remote.Fetch(ctx, repoDir, remote, ref); ferr != nil {
			return Basis{}, fmt.Errorf("the trusted anchor %s (%s/%s) is not in the clone, and fetching it failed: %w",
				shortSHA(tip), remote, branch, ferr)
		}
		if _, _, err := store.Commit(ctx, tip); err != nil {
			return Basis{}, fmt.Errorf("cannot read the trusted anchor %s (%s/%s) verified: %w", shortSHA(tip), remote, branch, err)
		}
	}
	b := Basis{Anchor: tip}
	if !pushBase {
		return b, nil
	}
	if b.PushBase, err = mergeBase(ctx, store, sha, tip); err != nil {
		return Basis{}, fmt.Errorf("the push base of %s against %s/%s (%s): %w", shortSHA(sha), remote, branch, shortSHA(tip), err)
	}
	return b, nil
}

// mergeBase is the one best common ancestor of sha and tip, from verified
// histories: "" when they share none, an error when there are several (a
// criss-cross, which kiln does not guess at) or a history cannot be read.
func mergeBase(ctx context.Context, store gitobj.Store, sha, tip string) (string, error) {
	if sha == tip {
		return sha, nil
	}
	// The usual case, a commit of the watched branch itself, without
	// reading the whole history.
	if line, err := store.FirstParents(ctx, tip, maxFirstParent); err == nil && slices.Contains(line, sha) {
		return sha, nil
	}
	ofTip, err := store.Ancestors(ctx, tip, maxAncestry)
	if err != nil {
		return "", err
	}
	if _, ok := ofTip[sha]; ok {
		return sha, nil
	}
	ofSHA, err := store.Ancestors(ctx, sha, maxAncestry)
	if err != nil {
		return "", err
	}
	common := map[string]bool{}
	for id := range ofSHA {
		if _, ok := ofTip[id]; ok {
			common[id] = true
		}
	}
	// A common ancestor below another is not a best one. Every ancestor of
	// a common commit is common, so the walk stays within ofSHA.
	below := map[string]bool{}
	var queue []string
	for id := range common {
		queue = append(queue, ofSHA[id]...)
	}
	for len(queue) > 0 {
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if below[id] {
			continue
		}
		below[id] = true
		queue = append(queue, ofSHA[id]...)
	}
	var best []string
	for id := range common {
		if !below[id] {
			best = append(best, id)
		}
	}
	switch len(best) {
	case 0:
		return "", nil
	case 1:
		return best[0], nil
	}
	slices.Sort(best)
	short := make([]string, len(best))
	for i, id := range best {
		short[i] = shortSHA(id)
	}
	return "", fmt.Errorf("%d merge bases (%s): kiln pins warden to one", len(best), strings.Join(short, ", "))
}

// pinsHelp says why warden's verify, per its usage, cannot be pinned to a
// Basis for key: --trusted-anchor, and --push-base for the tree key, scoped
// to key (warden#465). "" when it can.
func pinsHelp(help, key, binary string, pushBase bool) string {
	switch {
	case !serves(help, "trusted-anchor", key):
		return binary + " verify has no --trusted-anchor for the " + key + " key, so it would judge reuse against the clone's refs; upgrade warden (warden#465)"
	case pushBase && !serves(help, "push-base", key):
		return binary + " verify has no --push-base for the " + key + " key, so it would measure the push from the clone's refs; upgrade warden (warden#465)"
	}
	return ""
}

// refInput is warden#465's report of a pinned input: the commit, and
// where it came from ("caller", "ref <name>", "empty tree").
type refInput struct {
	Commit string `json:"commit"`
	Source string `json:"source"`
}

// basisMismatch says why v did not rest on b, or "" when it did: warden
// must report the anchor kiln passed, from the caller, and for the tree
// key the push base kiln passed, or the empty tree when it passed none.
func (v treeVerdict) basisMismatch(b Basis, pushBase bool) string {
	if a := v.TrustedAnchor; a == nil || a.Source != "caller" || a.Commit != b.Anchor {
		return fmt.Sprintf("warden did not judge against the trusted anchor %s kiln pinned (it reports %s)", shortSHA(b.Anchor), a.describe())
	}
	if !pushBase {
		return ""
	}
	p := v.PushBase
	switch {
	case b.PushBase != "" && (p == nil || p.Source != "caller" || p.Commit != b.PushBase):
		return fmt.Sprintf("warden did not measure from the push base %s kiln pinned (it reports %s)", shortSHA(b.PushBase), p.describe())
	case b.PushBase == "" && (p == nil || p.Source != "empty tree"):
		return fmt.Sprintf("warden did not measure from the empty tree, with no push base in common history (it reports %s)", p.describe())
	}
	return ""
}

func (r *refInput) describe() string {
	if r == nil {
		return "none"
	}
	return shortSHA(r.Commit) + " from " + r.Source
}
