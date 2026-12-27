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
	"errors"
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

// RemoteTip implements ports.Git: one ref, asked of the pinned remote.
func (g *Git) RemoteTip(ctx context.Context, remote, ref string) (string, bool, error) {
	sha, found, err := g.Remote.Tip(ctx, remote, ref)
	if err != nil {
		return "", false, fmt.Errorf("gitcli: ask %s for %s: %w", remote, ref, err)
	}
	return sha, found, nil
}

// RemoteRefs asks the pinned remote once for the branch, and for its tags
// and pull request heads when asked (#220). The branch's commit must be in
// the clone, which the fetch brought; a tag whose commit is not is left for
// a later tick.
func (g *Git) RemoteRefs(ctx context.Context, dir, remote, branch string, tags, pulls bool) (ports.RemoteRefs, error) {
	head := "refs/heads/" + branch
	patterns := []string{head}
	if tags {
		patterns = append(patterns, "refs/tags/*")
	}
	if pulls {
		patterns = append(patterns, "refs/pull/*/head")
	}
	refs, err := g.Remote.List(ctx, remote, patterns...)
	if err != nil {
		return ports.RemoteRefs{}, fmt.Errorf("gitcli: ask %s: %w", remote, err)
	}
	var out ports.RemoteRefs
	var tagRefs []remoteref.Ref
	for _, r := range refs {
		switch {
		case r.Name == head:
			out.Head = r.SHA
		case strings.HasPrefix(r.Name, "refs/tags/"):
			tagRefs = append(tagRefs, r)
		case strings.HasPrefix(r.Name, "refs/pull/"):
			if _, err := pullNumber(r.Name); err == nil {
				out.Pulls = append(out.Pulls, ports.Ref{Name: r.Name, SHA: r.SHA})
			}
		}
	}
	if out.Head == "" {
		return ports.RemoteRefs{}, fmt.Errorf("gitcli: %s has no %s", remote, head)
	}
	shas := []string{out.Head}
	for _, r := range tagRefs {
		shas = append(shas, r.SHA)
	}
	missing := g.missing(ctx, dir, shas)
	if missing[out.Head] {
		return ports.RemoteRefs{}, fmt.Errorf("gitcli: %s's %s (%s) is not fetched yet", remote, head, out.Head)
	}
	for _, r := range tagRefs {
		if !missing[r.SHA] {
			out.Tags = append(out.Tags, ports.Ref{Name: r.Name, SHA: r.SHA})
		}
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

// Since returns the paths that differ between base and head when base is an
// ancestor of head (#400): a rename as its old and its new path. Whatever
// git can't answer for sure is an error: a shallow history, which may hide
// the ancestry, a base that is no ancestor (a rewritten branch) or that git
// doesn't hold.
func (g *Git) Since(ctx context.Context, dir, base, head string) ([]string, error) {
	shallow, err := g.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{"rev-parse", "--is-shallow-repository"}, Dir: dir})
	switch {
	case err != nil:
		return nil, fmt.Errorf("git: cannot tell whether the clone is shallow: %w", err)
	case strings.TrimSpace(shallow.Stdout) != "false":
		return nil, errors.New("git: the clone is shallow, so what changed since an earlier commit can't be told")
	}
	for _, c := range []string{base, head} {
		if _, err := g.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{"cat-file", "-e", c + "^{commit}"}, Dir: dir}); err != nil {
			return nil, fmt.Errorf("git: %s is not a commit this clone holds", c)
		}
	}
	if _, err := g.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{"merge-base", "--is-ancestor", base, head}, Dir: dir}); err != nil {
		return nil, fmt.Errorf("git: %s is not an ancestor of %s: the history was rewritten", base, head)
	}
	out, err := g.Runner.Run(ctx, execx.Cmd{
		Name: "git",
		// --ignore-submodules=none: .gitmodules in the commit itself may
		// say to ignore a submodule, and a moved submodule must still count.
		Args: []string{"-c", "core.quotePath=false", "diff", "--name-only", "--no-renames",
			"--ignore-submodules=none", "-z", base, head, "--"},
		Dir: dir,
	})
	if err != nil {
		return nil, fmt.Errorf("git: what changed since %s: %w", base, err)
	}
	var paths []string
	for _, p := range strings.Split(out.Stdout, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}
