// Package gitcli answers the application's questions about a repository by
// running git.
//
// Every format string, tab-separated field and peeled annotated tag lives
// here. That is the point of the port it implements: the application asks what
// it wants to know, and none of the shape of git's output leaks past this
// file.
package gitcli

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// PullRefNamespace is where pull request heads are parked locally. A private
// namespace rather than refs/pull/*, so a fetch cannot collide with anything
// the operator keeps.
const PullRefNamespace = "refs/kiln/pr/"

// Git implements ports.Git over the git command line.
type Git struct {
	Runner execx.Runner
	// Remote is the watched remote as boot pinned it. HeadSHA, Tags and
	// RemotePullRefs ask it, never the clone (#220); unset, they fail.
	Remote remoteref.Remote
}

// New returns a Git backed by the given runner.
func New(r execx.Runner) *Git { return &Git{Runner: r} }

// fetchBatch bounds the refspecs on one git command line. Each is about forty
// bytes, so this stays far inside the smallest ARG_MAX a box is likely to have
// while still turning a few hundred open pull requests into one or two round
// trips. Not `git fetch --stdin`: that needs git 2.29, and a box's git is
// whatever its distribution shipped.
const fetchBatch = 256

func (g *Git) Fetch(ctx context.Context, dir, remote string, refspecs ...string) error {
	for batch := range slices.Chunk(refspecs, fetchBatch) {
		args := append([]string{"fetch", "--prune", "--quiet", remote}, batch...)
		if _, err := g.Runner.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir}); err != nil {
			return err
		}
	}
	return nil
}

// HeadSHA asks the remote for its branch's tip, not the clone's
// refs/remotes, which an untrusted run in a worktree of the clone can rewrite
// (#220). The commit must be in the clone already: the fetch brought it.
func (g *Git) HeadSHA(ctx context.Context, dir, remote, branch string) (string, error) {
	ref := "refs/heads/" + branch
	sha, found, err := g.Remote.Tip(ctx, remote, ref)
	switch {
	case err != nil:
		return "", fmt.Errorf("gitcli: resolve %s/%s: %w", remote, branch, err)
	case !found:
		return "", fmt.Errorf("gitcli: resolve %s/%s: the remote has no %s", remote, branch, ref)
	}
	if missing := g.missing(ctx, dir, []string{sha}); len(missing) > 0 {
		return "", fmt.Errorf("gitcli: resolve %s/%s: %s is not fetched yet", remote, branch, sha)
	}
	return sha, nil
}

// Tags asks the remote for its tags, each peeled to its commit, rather than
// listing the clone's refs/tags, where an untrusted run can plant or move one
// (#220). A tag whose commit the clone lacks is left for a later tick.
func (g *Git) Tags(ctx context.Context, dir, remote string) ([]ports.Ref, error) {
	refs, err := g.Remote.List(ctx, remote, "refs/tags/*")
	if err != nil {
		return nil, fmt.Errorf("gitcli: list tags: %w", err)
	}
	shas := make([]string, 0, len(refs))
	for _, r := range refs {
		shas = append(shas, r.SHA)
	}
	missing := g.missing(ctx, dir, shas)
	out := make([]ports.Ref, 0, len(refs))
	for _, r := range refs {
		if missing[r.SHA] {
			continue
		}
		out = append(out, ports.Ref{Name: r.Name, SHA: r.SHA})
	}
	return out, nil
}

// missing reports which of shas the clone does not hold as commits, in one
// git call.
func (g *Git) missing(ctx context.Context, dir string, shas []string) map[string]bool {
	out := map[string]bool{}
	if len(shas) == 0 {
		return out
	}
	var in strings.Builder
	for _, s := range shas {
		in.WriteString(s + "^{commit}\n")
	}
	res, err := g.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"cat-file", "--batch-check=%(objectname)"}, Dir: dir,
		Stdin: strings.NewReader(in.String()),
	})
	if err != nil {
		for _, s := range shas {
			out[s] = true
		}
		return out
	}
	present := map[string]bool{}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		present[strings.TrimSpace(line)] = true
	}
	for _, s := range shas {
		if !present[s] {
			out[s] = true
		}
	}
	return out
}

func (g *Git) PullRefs(ctx context.Context, dir string) ([]ports.Ref, error) {
	res, err := g.Runner.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"for-each-ref", "--format=%(refname)\t%(objectname)", PullRefNamespace},
		Dir:  dir,
	})
	if err != nil {
		return nil, fmt.Errorf("gitcli: list pull request refs: %w", err)
	}

	var out []ports.Ref
	for line := range strings.SplitSeq(res.Output(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		ref, sha, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		var number int
		if _, err := fmt.Sscanf(strings.TrimPrefix(ref, PullRefNamespace), "%d", &number); err != nil {
			continue
		}
		// Keyed by the ref a job carries, not by the local parking namespace,
		// so the application and its records name the same thing.
		out = append(out, ports.Ref{Name: fmt.Sprintf("refs/pull/%d/head", number), SHA: sha})
	}
	return out, nil
}

// RemotePullRefs asks the pinned remote for its pull request heads. It
// decides which commit a pull request's job builds (#220), so it goes
// through remoteref like every other trusted ask: the pinned URL, object
// ids checked, and only refs/pull/<N>/head itself.
func (g *Git) RemotePullRefs(ctx context.Context, _, remote string) ([]ports.Ref, error) {
	refs, err := g.Remote.List(ctx, remote, "refs/pull/*")
	if err != nil {
		return nil, fmt.Errorf("gitcli: list remote pull request refs: %w", err)
	}
	var out []ports.Ref
	for _, r := range refs {
		if _, err := pullNumber(r.Name); err != nil {
			continue
		}
		out = append(out, ports.Ref{Name: r.Name, SHA: r.SHA})
	}
	return out, nil
}

func (g *Git) DropPullRefs(ctx context.Context, dir string, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	// One update-ref over stdin rather than a process per ref: a box that ran
	// the wildcard fetch for months holds hundreds of them.
	var script strings.Builder
	for _, ref := range refs {
		n, err := pullNumber(ref)
		if err != nil {
			return err
		}
		fmt.Fprintf(&script, "delete %s%d\n", PullRefNamespace, n)
	}
	_, err := g.Runner.Run(ctx, execx.Cmd{
		Name:  "git",
		Args:  []string{"update-ref", "--stdin"},
		Dir:   dir,
		Stdin: strings.NewReader(script.String()),
	})
	if err != nil {
		return fmt.Errorf("gitcli: drop pull request refs: %w", err)
	}
	return nil
}

// pullNumber reads N out of exactly refs/pull/N/head.
func pullNumber(ref string) (int, error) {
	digits, ok := strings.CutPrefix(ref, "refs/pull/")
	if ok {
		digits, ok = strings.CutSuffix(digits, "/head")
	}
	n, err := strconv.Atoi(digits)
	if !ok || err != nil || n <= 0 {
		return 0, fmt.Errorf("gitcli: not a pull request ref: %q", ref)
	}
	return n, nil
}

func (g *Git) Contains(ctx context.Context, dir, sha, tip string) (bool, error) {
	if sha == "" || tip == "" {
		return false, nil
	}
	_, err := g.Runner.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"merge-base", "--is-ancestor", sha, tip},
		Dir:  dir,
	})
	// A non-zero exit is the answer "no", not a failure to answer.
	return err == nil, nil
}
