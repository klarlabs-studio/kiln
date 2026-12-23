package provenance

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

var _ ports.StatusPublisher = (*Warden)(nil)

// statusPublishCmd is warden's command that posts its status for a note
// already on the remote (warden ADR 0015, v0.50.0).
const statusPublishCmd = "status publish"

// CanPublishStatus implements ports.StatusPublisher: this warden has
// `status publish` (its usage names --commit, --key and --trusted-anchor),
// and the box has its pinned remote and keys to give it. Without the pinned
// remote warden would resolve the repository from the clone's own origin,
// which an untrusted run can rewrite (#236); without keys it has no signer
// to require.
func (w *Warden) CanPublishStatus(ctx context.Context) bool {
	if w.RemoteURL == "" || len(w.TrustedKeys) == 0 {
		return false
	}
	help := w.helpFor(ctx, statusPublishCmd)
	return hasFlag(help, "commit") && hasFlag(help, "key") && hasFlag(help, "trusted-anchor")
}

// PublishStatus implements ports.StatusPublisher: `warden status publish`
// for sha against remote, under the box's pinned keys and, where this
// warden takes them there, its retired ones. Warden takes a remote by name
// only (it asks git for its URL), so kiln first checks that the clone's
// URL for that name is the box's pinned one: the clone's remotes are
// untrusted runs' to rewrite (#236), and the status must go to, and the
// note be read from, the pinned repository. Warden verifies the note on
// the remote, reads the status setting from the repository's default
// branch, posts, and reads the note again (ADR 0015 §2). Its words go to
// the box's log, never into the error (#56).
func (w *Warden) PublishStatus(ctx context.Context, repoDir, remote, sha string) error {
	if !w.CanPublishStatus(ctx) {
		return fmt.Errorf("%w: %s cannot post its status for an existing note here", ports.ErrStatusUnpublished, w.Binary)
	}
	if err := w.pinnedRemote(ctx, repoDir, remote); err != nil {
		return err
	}
	args := append([]string{
		"status", "publish",
		"--commit", sha,
		"--remote", remote,
		"--key", strings.Join(w.TrustedKeys, ","),
	}, w.retiredArgs(ctx, statusPublishCmd, "warden's status for a republished note", attestTakesRetired)...)
	res, err := w.Runner.Run(ctx, execx.Cmd{Name: w.Binary, Args: args, Dir: repoDir})
	if err == nil {
		return nil
	}
	if detail := strings.TrimSpace(res.Stderr); detail != "" && w.Log != nil {
		w.Log.Warn("warden status publish did not post the status", "said", detail)
	}
	var notFound *execx.NotFoundError
	switch code, ok := execx.ExitCode(err); {
	case errors.As(err, &notFound):
		return fmt.Errorf("%w: %s is not on PATH", ports.ErrStatusUnpublished, w.Binary)
	case ok:
		return fmt.Errorf("%w: warden status publish exited %d (see the box's log)", ports.ErrStatusUnpublished, code)
	default:
		return fmt.Errorf("%w: warden status publish did not finish", ports.ErrStatusUnpublished)
	}
}

// pinnedRemote refuses a remote whose URL in the clone is not the box's
// pinned one. The URL is never repeated: an https remote can carry a token.
func (w *Warden) pinnedRemote(ctx context.Context, repoDir, remote string) error {
	res, err := w.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{"remote", "get-url", "--", remote}, Dir: repoDir})
	url := strings.TrimSpace(res.Stdout)
	if w.Canonical != nil {
		url = w.Canonical(url)
	}
	if err != nil || url == "" || url != w.RemoteURL {
		return fmt.Errorf("%w: the clone's remote %q is not the box's pinned remote", ports.ErrStatusUnpublished, remote)
	}
	return nil
}
