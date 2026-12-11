package boot

import (
	"context"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// ClaimError is an event claim kiln will not grant. Refused is true when the
// clone contradicts the claim, false when the claim cannot be checked at all
// (kilnd answers 403 and 400).
type ClaimError struct {
	Refused bool
	msg     string
}

func (e *ClaimError) Error() string { return e.msg }

func badClaim(format string, args ...any) error {
	return &ClaimError{msg: fmt.Sprintf(format, args...)}
}

func refusedClaim(format string, args ...any) error {
	return &ClaimError{Refused: true, msg: fmt.Sprintf(format, args...)}
}

// CheckClaim decides whether a remote caller's push or tag claim is true of the
// clone, and returns the ref the run is recorded under.
//
// The event decides the policy: push and tag get the operator's secrets,
// publish and the provenance skip. A bearer token proves who may ask for a
// build, not what the build is, so the claim is checked against refs only a
// fetch from the operator's remote can move:
//
//   - push: the commit is contained in the branch the ref names, as the
//     remote-tracking branch or the local one. No ref is a push on the
//     watched branch.
//   - tag: the tag the ref names peels to the commit.
//
// A pull request claims nothing; its trust is the fork decision.
func (d *Deps) CheckClaim(ctx context.Context, event isolation.Event, ref, commitish string) (string, error) {
	if event == isolation.EventPullRequest {
		return ref, nil
	}
	sha, err := worktree.ResolveSHA(ctx, d.Runner, d.Dir, commitish)
	if err != nil {
		return "", badClaim("resolve %s: %v", commitish, err)
	}

	watched, remote := d.Pipeline.Watch.Ref, d.Pipeline.Watch.Remote
	if watched == "" {
		watched = "main"
	}
	if remote == "" {
		remote = "origin"
	}

	switch event {
	case isolation.EventPush:
		if ref == "" {
			ref = "refs/heads/" + watched
		}
		branch, ok := strings.CutPrefix(ref, "refs/heads/")
		if !ok || branch == "" {
			return "", badClaim("a push names a branch: ref %q is not refs/heads/<branch>", ref)
		}
		for _, tip := range []string{"refs/remotes/" + remote + "/" + branch, ref} {
			if contains(ctx, d.Runner, d.Dir, sha, tip) {
				return ref, nil
			}
		}
		return "", refusedClaim("%s is not on %s in this clone; push authority is not granted "+
			"(fetch the branch first if it was just pushed)", sha, ref)

	case isolation.EventTag:
		tag, ok := strings.CutPrefix(ref, "refs/tags/")
		if !ok || tag == "" {
			return "", badClaim("a tag run names its tag: ref %q is not refs/tags/<tag>", ref)
		}
		tagged, err := worktree.ResolveSHA(ctx, d.Runner, d.Dir, ref)
		if err != nil {
			return "", refusedClaim("this clone has no tag %s; tag authority is not granted", tag)
		}
		if tagged != sha {
			return "", refusedClaim("tag %s is %s, not %s; tag authority is not granted", tag, tagged, sha)
		}
		return ref, nil
	}
	return "", badClaim("event %q has no claim kilnd can check", event)
}

// contains reports whether sha is an ancestor of (or is) tip. A missing tip
// is a no, not an error.
func contains(ctx context.Context, r execx.Runner, dir, sha, tip string) bool {
	_, err := r.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"merge-base", "--is-ancestor", sha, tip}, Dir: dir,
	})
	return err == nil
}
