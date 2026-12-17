package publish

import (
	"context"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"

	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// movable reports whether a build of sha on ref may move :latest and the
// version tags (#144). A tag names its own commit, so a tag build always
// may. A branch build may only when sha is the tip of that branch on remote,
// asked of the remote now: refs/heads and refs/remotes in the clone are
// writable by untrusted runs, which could otherwise have a commit of their
// own move :latest (#220). An older commit, a branch the remote lacks, or a
// remote that cannot be asked publishes only its sha- tag.
func movable(ctx context.Context, tips remoteref.Remote, log ports.Logger, remote, sha, ref string) bool {
	if strings.HasPrefix(ref, "refs/tags/") {
		return true
	}
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || branch == "" {
		return false
	}
	tip, found, err := tips.Tip(ctx, remote, ref)
	switch {
	case err != nil:
		log.Warn("publish: could not ask the remote for the branch tip; only the sha- tag is published",
			"ref", ref, "err", err)
	case !found:
		log.Warn("publish: the remote has no such branch; only the sha- tag is published", "ref", ref)
	case tip != sha:
		log.Info("publish: not the remote's tip of the branch; only the sha- tag is published",
			"ref", ref, "sha", sha, "tip", tip)
	}
	return err == nil && found && tip == sha
}
