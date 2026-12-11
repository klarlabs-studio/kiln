package publish

import (
	"context"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// movable reports whether a build of sha on ref may move :latest and the
// version tags (#144). A tag names its own commit, so a tag build always
// may. A branch build may only when sha is the branch's current tip in the
// clone, local or under any remote; an older commit, or a branch the clone
// cannot show, publishes only its sha- tag.
func movable(ctx context.Context, r execx.Runner, dir, sha, ref string) bool {
	if strings.HasPrefix(ref, "refs/tags/") {
		return true
	}
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || branch == "" {
		return false
	}
	res, err := r.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{"for-each-ref", "--format=%(refname)", "--points-at", sha, "refs/heads/", "refs/remotes/"},
		Dir:  dir,
	})
	if err != nil {
		return false
	}
	for _, name := range strings.Fields(res.Stdout) {
		if name == ref || (strings.HasPrefix(name, "refs/remotes/") && strings.HasSuffix(name, "/"+branch)) {
			return true
		}
	}
	return false
}
