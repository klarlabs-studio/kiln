// Package remoteref asks the remote itself which commit a ref names.
//
// A box's clone is shared: an untrusted run's gate executes in a worktree of
// it and can write its .git, refs included (docs/isolation.md). A branch tip,
// a tag or a parked pull request head read from the clone is therefore only
// what the last writer left there, which may be a pull request's gate rather
// than a fetch (#220). Every trusted decision that rests on "this commit is
// the tip of that ref" asks the remote here instead: `git ls-remote`, at the
// moment of the decision, through the remote URL in .git/config, which the
// git guard restores after every untrusted run and refuses to trust while a
// change is pending (#141).
//
// The clone still holds the objects: a commit is named by its hash, so a
// forged object cannot pass for the remote's. Replace refs are off for every
// git kiln starts (execx.hardenedGitConfig).
package remoteref

import (
	"context"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// Ref is a ref on the remote and the commit it resolves to: an annotated
// tag is peeled to its commit.
type Ref struct {
	Name string
	SHA  string
}

// List returns the remote's refs that match patterns, each peeled to the
// commit it names. A pattern ending in "*" matches every ref under that
// prefix; any other pattern matches that exact ref only. ls-remote matches a
// pattern against the tail of a ref name (refs/heads/main also matches
// refs/heads/x/refs/heads/main), so its answer is filtered here.
func List(ctx context.Context, r execx.Runner, dir, remote string, patterns ...string) ([]Ref, error) {
	if remote == "" || strings.HasPrefix(remote, "-") {
		return nil, fmt.Errorf("remoteref: %q is not a remote", remote)
	}
	args := []string{"ls-remote", "--", remote}
	for _, p := range patterns {
		args = append(args, p)
		// An exact pattern does not match the peeled line of an annotated
		// tag, ref^{}; ask for it too, or the tag reads as its own object.
		if !strings.HasSuffix(p, "*") {
			args = append(args, p+"^{}")
		}
	}
	res, err := r.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir})
	if err != nil {
		return nil, fmt.Errorf("remoteref: ask %s for %s: %w", remote, strings.Join(patterns, " "), err)
	}

	var order []string
	direct := map[string]string{}
	peeled := map[string]string{}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok || !isObjectID(sha) {
			continue
		}
		if base, isPeeled := strings.CutSuffix(name, "^{}"); isPeeled {
			peeled[base] = sha
			continue
		}
		if !matches(name, patterns) {
			continue
		}
		if _, seen := direct[name]; !seen {
			order = append(order, name)
		}
		direct[name] = sha
	}

	out := make([]Ref, 0, len(order))
	for _, name := range order {
		sha := direct[name]
		if p, ok := peeled[name]; ok {
			sha = p
		}
		out = append(out, Ref{Name: name, SHA: sha})
	}
	return out, nil
}

// Tip returns the commit the remote's ref names, and whether the remote has
// that ref at all. An error means the remote could not be asked: a caller
// deciding trust treats it as a refusal, never as the clone's answer.
func Tip(ctx context.Context, r execx.Runner, dir, remote, ref string) (string, bool, error) {
	if ref == "" || strings.Contains(ref, "*") {
		return "", false, fmt.Errorf("remoteref: %q is not one ref", ref)
	}
	refs, err := List(ctx, r, dir, remote, ref)
	if err != nil {
		return "", false, err
	}
	for _, got := range refs {
		if got.Name == ref {
			return got.SHA, true, nil
		}
	}
	return "", false, nil
}

func matches(name string, patterns []string) bool {
	for _, p := range patterns {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(name, prefix) {
				return true
			}
			continue
		}
		if name == p {
			return true
		}
	}
	return false
}

// isObjectID accepts a SHA-1 or SHA-256 object id in hex.
func isObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
