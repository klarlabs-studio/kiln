package boot

import (
	"context"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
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
// build, not what the build is, so the claim is checked against the remote
// itself, asked now (remoteref, git ls-remote). Not against refs in the
// clone: a pull request's gate runs in a worktree of it and can rewrite
// refs/remotes/*, refs/heads/* and refs/tags/* (#220). A remote that cannot be
// asked grants nothing.
//
//   - push: the commit is the tip of the remote's branch the ref names. No
//     ref is a push on the watched branch.
//   - tag: the remote's tag the ref names peels to the commit.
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
		// The tip, not any ancestor: rebuilding an old commit as a push
		// would re-sign it and move :latest back to it (#144).
		tip, found, err := remoteref.Tip(ctx, d.Runner, d.Dir, remote, ref)
		switch {
		case err != nil:
			return "", refusedClaim("%s could not be asked for the tip of %s; push authority is not granted: %v",
				remote, ref, err)
		case !found:
			return "", refusedClaim("%s has no %s; push authority is not granted", remote, ref)
		case tip != sha:
			return "", refusedClaim("%s is not the tip of %s on %s (%s is); push authority is not granted",
				sha, ref, remote, tip)
		}
		return ref, nil

	case isolation.EventTag:
		tag, ok := strings.CutPrefix(ref, "refs/tags/")
		if !ok || tag == "" {
			return "", badClaim("a tag run names its tag: ref %q is not refs/tags/<tag>", ref)
		}
		tagged, found, err := remoteref.Tip(ctx, d.Runner, d.Dir, remote, ref)
		switch {
		case err != nil:
			return "", refusedClaim("%s could not be asked for tag %s; tag authority is not granted: %v", remote, tag, err)
		case !found:
			return "", refusedClaim("%s has no tag %s; tag authority is not granted", remote, tag)
		case tagged != sha:
			return "", refusedClaim("tag %s on %s is %s, not %s; tag authority is not granted", tag, remote, tagged, sha)
		}
		return ref, nil
	}
	return "", badClaim("event %q has no claim kilnd can check", event)
}
