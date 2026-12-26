package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
	"go.klarlabs.de/kiln/internal/infrastructure/gitguard"
	"go.klarlabs.de/kiln/internal/infrastructure/pipelinefile"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// setUpPush gives the box one way to publish its proof notes that needs
// nobody present (#193).
//
// A box that passed its gate and could not push refs/notes/warden reruns the
// whole gate to try again. Under launchd the usual cause is an SSH key whose
// passphrase lives in the login agent, which a scheduled job cannot count on.
// So install moves a github.com SSH remote to HTTPS, which kiln's own git
// reaches with kiln's token, unless --keep-ssh says the operator has a key
// that needs no agent. Done before the schedule loads, because RunAtLoad
// starts the first tick at once.
func (a *agent) setUpPush(ctx context.Context, io IO) error {
	remote, err := watchedRemote(a.repo)
	if err != nil {
		return err
	}
	guard := a.guard
	if guard == nil {
		// The records the box will read: its own KILN_GITGUARD_DIR, carried
		// from this shell into its unit, or the default.
		guard = &gitguard.Guard{StateDir: a.env["KILN_GITGUARD_DIR"]}
	}
	// The move is kiln's own write to the clone's config, which the git
	// guard's baseline takes in, or every later trusted run would refuse
	// (#237 review).
	var s gitcred.Setup
	err = guard.Rewrite(ctx, a.repo, func() (err error) {
		s, err = gitcred.Install(ctx, execx.NewSystem(), a.repo, remote, a.keepSSH)
		return err
	})
	if err != nil {
		var exit *execx.ExitError
		if errors.As(err, &exit) && s.Transport == "" {
			io.printf("  push  no remote %q: a gate's note stays on this box\n", remote)
			return nil
		}
		return err
	}

	switch {
	case s.From != "":
		io.printf("  push  %s moved from %s to %s: kiln publishes the box's proof notes with its "+
			"own token when warden's push cannot, not through an SSH agent\n",
			remote, gitcred.RedactURL(s.From), gitcred.RedactURL(s.To))
	case s.Transport == gitcred.TransportHTTPS:
		io.printf("  push  %s is HTTPS: kiln publishes the box's proof notes with its own token\n", remote)
	case s.Transport == gitcred.TransportSSH:
		io.printf("  push  %s stays on SSH: the box's key must work without a passphrase or an agent\n", remote)
	default:
		io.printf("  push  %s is not github.com over SSH or HTTPS: kiln's token is not offered to it\n", remote)
	}
	io.print("        `kiln doctor` dry-runs the push the way the schedule makes it\n")
	a.warnWardensPush(ctx, io, remote)
	return nil
}

// warnWardensPush says, before the schedule loads, when warden will push the
// box's note itself (its .warden.yaml posts warden's status) and that push,
// made with this account's credentials and none of kiln's, cannot get
// through with nobody present (#204): every gate would pass and publish no
// proof. A warning, not a refusal: the credential is the operator's to set
// up, and doctor checks it again.
func (a *agent) warnWardensPush(ctx context.Context, io IO, remote string) {
	plain := execx.NewSystem()
	if !wardenPushes(ctx, plain, a.repo) {
		return
	}
	switch res := notesProbe(ctx, plain, a.repo, remote); res.Verdict {
	case gitcred.ProbeOK, gitcred.ProbeNoRemote:
	default:
		detail := res.Detail
		if res.Verdict == gitcred.ProbeNeedsAgent {
			detail = "it gets through only with this shell's SSH agent"
		}
		io.printf("  warn  warden pushes %s itself here (its .warden.yaml posts warden's status), with your "+
			"credentials, not kiln's token, and that push fails with nobody present: %s. Every gate will pass "+
			"and publish no proof (#204): %s\n", provenance.NotesRef, detail, wardenPushRemedy)
	}
}

// watchedRemote is the remote the box fetches from and warden pushes to.
func watchedRemote(repo string) (string, error) {
	p, err := pipelinefile.LoadDir(repo)
	switch {
	case errors.Is(err, config.ErrNotFound):
		return "origin", nil
	case err != nil:
		return "", fmt.Errorf("read the pipeline for its remote: %w", err)
	}
	if p.Watch.Remote == "" {
		return "origin", nil
	}
	return p.Watch.Remote, nil
}

// recordRemoteURL writes the watched remote's URL into the unit as
// KILN_REMOTE_URL (#220). It is the only URL the box's trusted decisions
// ask; boot never reads one from the clone, whose configuration untrusted
// runs can write. A URL exported in the installing shell wins; otherwise the
// clone's, read now with the operator here to see it. A GitHub URL is
// recorded as https so the box's token answers.
func (a *agent) recordRemoteURL(ctx context.Context, io IO) {
	if url := a.env["KILN_REMOTE_URL"]; url != "" {
		a.env["KILN_REMOTE_URL"] = boot.CanonicalRemoteURL(url)
		io.printf("  remote %s (KILN_REMOTE_URL): trusted decisions ask this URL only\n", gitcred.RedactURL(a.env["KILN_REMOTE_URL"]))
		return
	}
	remote, err := watchedRemote(a.repo)
	if err == nil {
		var res execx.Result
		res, err = execx.NewSystem().Run(ctx, execx.Cmd{
			Name: "git", Args: []string{"remote", "get-url", "--", remote}, Dir: a.repo,
		})
		if url := strings.TrimSpace(res.Stdout); err == nil && url != "" {
			a.env["KILN_REMOTE_URL"] = boot.CanonicalRemoteURL(url)
			io.printf("  remote %s, recorded as KILN_REMOTE_URL: trusted decisions ask this URL only.\n"+
				"         Check it is the repository you mean; reinstall to change it\n", gitcred.RedactURL(a.env["KILN_REMOTE_URL"]))
			return
		}
	}
	io.print("  remote none recorded: push and tag claims are refused and :latest does not move\n" +
		"         until KILN_REMOTE_URL is set and the box reinstalled\n")
}
