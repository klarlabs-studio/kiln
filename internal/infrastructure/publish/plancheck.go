package publish

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// PlanCheck is ports.PlanCheck for images (#374): each image's Dockerfile
// must be a file, and its context a directory, in the tree of the commit
// being published. That tree is what the build's worktree holds, so a path
// it lacks fails the build; the clone's own files and later commits do not
// count. One `git cat-file --batch-check` asks for every path at once.
//
// It is a check that fails early, not a trust decision: a clone whose
// objects an untrusted run rewrote (#241) can only make it pass where the
// build then fails, as it did before this check.
type PlanCheck struct {
	Runner execx.Runner
}

// lookup is one path the plan needs, and what it must be in the tree.
type lookup struct {
	image, field, given, clean, want string
}

// CheckPlan checks every image of the plan and names every problem.
func (c PlanCheck) CheckPlan(ctx context.Context, repoDir, sha string, artifacts []config.Artifact) error {
	var problems []string
	var asks []lookup
	for _, a := range artifacts {
		if a.Kind != config.KindImage {
			continue
		}
		for _, l := range []lookup{
			{image: a.Image, field: "dockerfile", given: a.Dockerfile, want: "blob"},
			{image: a.Image, field: "context", given: a.Context, want: "tree"},
		} {
			clean, err := inTree(l.given)
			if err != nil {
				problems = append(problems, fmt.Sprintf("image %s: %s %s %v", l.image, l.field, l.given, err))
				continue
			}
			l.clean = clean
			asks = append(asks, l)
		}
	}
	if len(asks) > 0 {
		found, err := c.types(ctx, repoDir, sha, asks)
		if err != nil {
			return err
		}
		for i, l := range asks {
			if found[i] == l.want {
				continue
			}
			what := "a file"
			if l.want == "tree" {
				what = "a directory"
			}
			problems = append(problems, fmt.Sprintf("image %s: %s %s is not %s in commit %s",
				l.image, l.field, l.given, what, run.ShortSHA(sha)))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// inTree is the path as git names it in a tree, or why it names nothing
// there.
func inTree(given string) (string, error) {
	p := strings.TrimSpace(given)
	if strings.ContainsAny(p, "\n\r\x00") {
		return "", errors.New("is not a path kiln can look up")
	}
	if path.IsAbs(p) || strings.HasPrefix(p, `\`) {
		return "", errors.New("is outside the repository")
	}
	clean := path.Clean(p)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("is outside the repository")
	}
	return clean, nil
}

// types is the object type each path names in the commit's tree, empty
// for one it does not name.
func (c PlanCheck) types(ctx context.Context, repoDir, sha string, asks []lookup) ([]string, error) {
	var in strings.Builder
	for _, l := range asks {
		if l.clean == "." {
			fmt.Fprintf(&in, "%s^{tree}\n", sha)
		} else {
			fmt.Fprintf(&in, "%s:%s\n", sha, l.clean)
		}
	}
	res, err := c.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"cat-file", "--batch-check"}, Dir: repoDir, Stdin: strings.NewReader(in.String()),
	})
	if err != nil {
		return nil, fmt.Errorf("publish: look up the plan's paths in commit %s: %w", run.ShortSHA(sha), err)
	}
	lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
	if len(lines) != len(asks) {
		return nil, fmt.Errorf("publish: git answered %d lines for %d paths of commit %s", len(lines), len(asks), run.ShortSHA(sha))
	}
	types := make([]string, len(asks))
	for i, line := range lines {
		// "<oid> <type> <size>", or "<name> missing" / "<name> ambiguous".
		fields := strings.Fields(line)
		if len(fields) == 3 {
			types[i] = fields[1]
		}
	}
	return types, nil
}
