package provenance

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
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
// fetch and push URLs for that name are the box's pinned repository: the
// status must go to, and the note be read from, that repository. Warden
// verifies the note on the remote, reads the status setting from anchor,
// the default branch's commit kiln read it from, or without one from the
// remote default branch's tip, posts, and reads the note again (ADR 0015
// §2). Its words go to the box's log, never into the error (#56).
func (w *Warden) PublishStatus(ctx context.Context, repoDir, remote, sha, anchor string) error {
	if !w.CanPublishStatus(ctx) {
		return fmt.Errorf("%w: %s cannot post its status for an existing note here", ports.ErrStatusUnpublished, w.Binary)
	}
	if anchor != "" && !isFullSHA(anchor) {
		return fmt.Errorf("%w: the default branch's tip to anchor warden to is not a full commit id", ports.ErrStatusUnpublished)
	}
	if err := w.PinnedRemote(ctx, repoDir, remote); err != nil {
		return err
	}
	args := []string{
		"status", "publish",
		"--commit", sha,
		"--remote", remote,
		"--key", strings.Join(w.TrustedKeys, ","),
	}
	if anchor != "" {
		// Warden reads its status setting from this commit, the one kiln
		// read it from, not from the default branch's tip as it stands
		// when warden asks again.
		args = append(args, "--trusted-anchor", anchor)
	}
	args = append(args, w.retiredArgs(ctx, statusPublishCmd, "warden's status for a republished note", attestTakesRetired)...)
	res, err := w.Runner.Run(ctx, execx.Cmd{Name: w.Binary, Args: args, Dir: repoDir})
	if err == nil {
		return nil
	}
	if detail := strings.TrimSpace(res.Stderr); detail != "" && w.Log != nil {
		w.Log.Warn("warden status publish did not post the status", "said", gitcred.RedactURLsIn(detail))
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

// PinnedRemote refuses a remote of the clone that is not the box's pinned
// one: its fetch URL, which warden reads the note from, and every push URL,
// which a push of the note goes to (`git remote get-url --push --all`, with
// git's URL rewriting applied). The URLs are never repeated: an https
// remote can carry a token.
func (w *Warden) PinnedRemote(ctx context.Context, repoDir, remote string) error {
	refuse := fmt.Errorf("%w: the clone's remote %q is not the box's pinned remote", ports.ErrStatusUnpublished, remote)
	fetch, err := w.remoteURLs(ctx, repoDir, "get-url", "--", remote)
	if err != nil || len(fetch) != 1 || fetch[0] != w.RemoteURL {
		return refuse
	}
	push, err := w.remoteURLs(ctx, repoDir, "get-url", "--push", "--all", "--", remote)
	if err != nil || len(push) == 0 {
		return refuse
	}
	for _, url := range push {
		if url != w.RemoteURL {
			return refuse
		}
	}
	return nil
}

// remoteURLs is what `git remote <args>` prints in the clone, one URL a
// line, canonicalized as the box compares remotes.
func (w *Warden) remoteURLs(ctx context.Context, repoDir string, args ...string) ([]string, error) {
	res, err := w.Runner.Run(ctx, execx.Cmd{Name: "git", Args: append([]string{"remote"}, args...), Dir: repoDir})
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		url := strings.TrimSpace(line)
		if url == "" {
			continue
		}
		if w.Canonical != nil {
			url = w.Canonical(url)
		}
		urls = append(urls, url)
	}
	return urls, nil
}
