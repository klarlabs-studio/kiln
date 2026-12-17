package cli

import (
	"context"
	"errors"
	"fmt"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
	"go.klarlabs.de/kiln/internal/infrastructure/pipelinefile"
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
	s, err := gitcred.Install(ctx, execx.NewSystem(), a.repo, remote, a.keepSSH)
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
	return nil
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
