package cli

import (
	"context"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// notesProbe is gitcred.Probe; a test stands in its own.
var notesProbe = gitcred.Probe

// wardenPushRemedy is how a box gives warden's own push a credential that
// answers with nobody present.
const wardenPushRemedy = "give this account a git credential helper for github.com that answers without a " +
	"terminal (for example `gh auth setup-git`, or the osxkeychain helper with a stored token), or an SSH " +
	"key with no passphrase and no agent"

// wardenPushes reports whether warden pushes the box's note itself, with
// the operator's credentials, rather than kiln with its token: where the
// commit's warden configuration posts warden's own status (status.enabled),
// warden posts it only from a run in which it pushed the note, so kiln
// never pushes for it (#198, #204). The commit is the checkout's HEAD; one
// kiln cannot read is taken as yes, as the engine takes it.
func wardenPushes(ctx context.Context, r execx.Runner, dir string) bool {
	res, err := r.Run(ctx, execx.Cmd{Name: "git", Dir: dir, Args: []string{"rev-parse", "--verify", "--quiet", "HEAD^{commit}"}})
	if err != nil {
		return false // no commit: nothing gates yet
	}
	posts, _ := provenance.NewNotes(r).WardenPostsStatus(ctx, dir, strings.TrimSpace(res.Stdout))
	return posts
}

// checkWardensPush probes, where warden pushes the note itself, that push
// as warden makes it: with this account's own credentials and none of
// kiln's, no terminal, no SSH agent (#204). Kiln's own probe answers for
// kiln's token, which warden's push never has: a box whose only github.com
// credential is kiln's passes every gate and publishes no proof.
func (r *doctorReport) checkWardensPush(ctx context.Context, plain execx.Runner, dir, remote string) {
	if !wardenPushes(ctx, plain, dir) {
		return
	}
	res := notesProbe(ctx, plain, dir, remote)
	switch res.Verdict {
	case gitcred.ProbeOK:
		r.ok("warden pushes %s itself here (its .warden.yaml posts warden's status), with this account's "+
			"credentials, and that push gets through with nobody present", provenance.NotesRef)
	case gitcred.ProbeNoRemote:
	case gitcred.ProbeNeedsAgent:
		r.warn("warden pushes %s itself here (its .warden.yaml posts warden's status), with this account's "+
			"credentials, not kiln's token, and %s (%s) accepts it only through this shell's SSH agent (#204): "+
			"%s", provenance.NotesRef, remote, gitcred.RedactURL(res.URL), wardenPushRemedy)
	default:
		r.fail("warden pushes %s itself here (its .warden.yaml posts warden's status), with this account's "+
			"credentials, not kiln's token, and %s (%s) refuses that push with nobody present: %s. Every gate "+
			"will pass and publish no proof (#204): %s", provenance.NotesRef, remote, gitcred.RedactURL(res.URL),
			res.Detail, wardenPushRemedy)
	}
}
