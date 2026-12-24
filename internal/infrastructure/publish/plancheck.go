package publish

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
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
			problems = append(problems, fmt.Sprintf("image %s: %s %s %s",
				l.image, l.field, l.given, notFound(found[i], l.want, sha)))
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

// The answers `git cat-file --batch-check --follow-symlinks` gives for a
// link it cannot follow within the tree, each with the length of the line
// after it (#374 review).
const (
	linkDangling = "dangling" // its target is not in the tree
	linkOutside  = "symlink"  // its target is outside the repository
	linkLoop     = "loop"     // it leads back to itself
	linkNotDir   = "notdir"   // a path through it goes on below a file
)

// types is the object type each path names in the commit's tree, its link
// followed within the tree as the build's worktree resolves it; one of the
// link answers above for a link that ends nowhere; or empty for a path it
// does not name.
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
		Name: "git", Args: []string{"cat-file", "--batch-check", "--follow-symlinks"}, Dir: repoDir,
		Stdin: strings.NewReader(in.String()),
	})
	if err != nil {
		return nil, fmt.Errorf("publish: look up the plan's paths in commit %s: %w", run.ShortSHA(sha), err)
	}
	types, err := readBatchCheck(res.Stdout, len(asks))
	if err != nil {
		return nil, fmt.Errorf("publish: look up the plan's paths in commit %s: %w", run.ShortSHA(sha), err)
	}
	return types, nil
}

// readBatchCheck reads one answer per path: "<oid> <type> <size>" for a
// find; "<sha>:<path> missing" (or "ambiguous"), whose path may hold
// spaces, for none; and "<link answer> <n>" followed by n bytes and a
// newline for a link that ends nowhere. The bytes are git's, never kept.
func readBatchCheck(out string, n int) ([]string, error) {
	types := make([]string, 0, n)
	for len(types) < n {
		line, rest, ok := strings.Cut(out, "\n")
		if !ok {
			return nil, fmt.Errorf("git answered %d of %d paths", len(types), n)
		}
		out = rest
		fields := strings.Fields(line)
		switch {
		case len(fields) == 3 && isObjectID(fields[0]):
			types = append(types, fields[1])
		case len(fields) == 2 && slices.Contains([]string{linkDangling, linkOutside, linkLoop, linkNotDir}, fields[0]):
			size, err := strconv.Atoi(fields[1])
			if err != nil || size < 0 || size >= len(out) || out[size] != '\n' {
				return nil, fmt.Errorf("git answered a %s without the line it announced", fields[0])
			}
			out = out[size+1:]
			types = append(types, fields[0])
		default:
			types = append(types, "")
		}
	}
	if out != "" {
		return nil, fmt.Errorf("git answered more than the %d paths asked", n)
	}
	return types, nil
}

// notFound says why a path is not what the plan needs: want is "blob" or
// "tree", found what readBatchCheck read for it.
func notFound(found, want, sha string) string {
	switch found {
	case linkDangling:
		return "is a symbolic link to nothing in commit " + run.ShortSHA(sha)
	case linkOutside:
		return "is a symbolic link out of the repository"
	case linkLoop:
		return "is a symbolic link loop"
	}
	if want == "tree" {
		return "is not a directory in commit " + run.ShortSHA(sha)
	}
	return "is not a file in commit " + run.ShortSHA(sha)
}

// isObjectID tells a SHA-1 or SHA-256 object id: lower-case hex, 40 or 64
// digits, as git prints one.
func isObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
