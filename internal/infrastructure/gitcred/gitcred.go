// Package gitcred gives a box one way to push refs/notes/warden that needs
// nobody present (#193), and checks that it works.
//
// The failure it exists for: a box whose remote was git@github.com:… passed
// its gate and could not publish the proof note, three times, with
// "Permission denied (publickey)". The schedule ran under launchd, the key had
// a passphrase, and the login agent did not have it loaded at those moments.
// Every such failure cost a full gate rerun. The same box switched to HTTPS
// with a token helper and published at once.
//
// So a box pushes over HTTPS with the token kiln already holds (`kiln login`,
// GITHUB_TOKEN or a GitHub App). Kiln puts that token in TokenEnv for its own
// process, and the repository's credential helper reads it from there and
// nowhere else. The helper therefore holds nothing: a fork's gate runs with a
// scrubbed environment, TokenEnv is not in it, and the helper answers it with
// nothing. A helper that read the keychain itself would hand the token to any
// process that asked.
package gitcred

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// TokenEnv carries the token a trusted run's git pushes with. Its name matches
// execx's secret markers, so a run without secrets never sees it.
const TokenEnv = "KILN_GIT_TOKEN"

// helperKey scopes the helper to github.com, the one host the token is for.
const helperKey = "credential.https://github.com.helper"

// helper is what git runs for a credential. It reads the request, ignores
// store and erase, and answers get only from TokenEnv. x-access-token is the
// user name GitHub accepts for both a personal and an App installation token.
const helper = `!f() { cat >/dev/null; test "$1" = get || return 0; test -n "$` + TokenEnv +
	`" || return 0; printf 'username=x-access-token\npassword=%s\n' "$` + TokenEnv + `"; }; f`

// probeTimeout bounds the dry-run push. A remote that has not answered by now
// would not answer a box either, and doctor must not hang on it.
const probeTimeout = 30 * time.Second

// Transport is how a remote URL is reached.
type Transport string

const (
	TransportHTTPS Transport = "https"
	TransportSSH   Transport = "ssh"
	// TransportLocal is a path or file:// URL: no credential is involved.
	TransportLocal Transport = "local"
)

// Classify says how git reaches url.
func Classify(raw string) Transport {
	switch {
	case strings.HasPrefix(raw, "https://"), strings.HasPrefix(raw, "http://"):
		return TransportHTTPS
	case strings.HasPrefix(raw, "ssh://"), strings.HasPrefix(raw, "git+ssh://"), strings.HasPrefix(raw, "ssh+git://"):
		return TransportSSH
	case strings.Contains(raw, "://"):
		return TransportLocal
	}
	// git's scp-like form, user@host:path. A colon before any slash is what
	// git itself uses to tell it from a local path.
	colon, slash := strings.Index(raw, ":"), strings.Index(raw, "/")
	if colon > 0 && (slash < 0 || colon < slash) {
		return TransportSSH
	}
	return TransportLocal
}

// GitHubHTTPS returns the HTTPS URL of a github.com SSH remote.
func GitHubHTTPS(raw string) (string, bool) {
	if Classify(raw) != TransportSSH {
		return "", false
	}
	var host, path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", false
		}
		host, path = u.Hostname(), strings.TrimPrefix(u.Path, "/")
	} else {
		userHost, p, _ := strings.Cut(raw, ":")
		_, h, found := strings.Cut(userHost, "@")
		if !found {
			h = userHost
		}
		host, path = h, p
	}
	if !strings.EqualFold(host, "github.com") {
		return "", false
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if owner, repo, ok := strings.Cut(path, "/"); !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", false
	}
	return "https://github.com/" + path + ".git", true
}

// Setup is what Install changed.
type Setup struct {
	// Remote is the remote's name.
	Remote string
	// Transport is how the remote is reached after Install.
	Transport Transport
	// From and To are the remote's URL before and after, when Install moved
	// it from SSH to HTTPS. Both empty when it did not.
	From, To string
	// Helper reports that kiln's credential helper is configured.
	Helper bool
}

// Install gives the repository's remote a path to GitHub that needs no agent
// and no prompt: a github.com SSH remote moves to HTTPS (unless keepSSH), and
// a github.com HTTPS remote gets kiln's credential helper ahead of any other.
// Another forge, or SSH kept on purpose, is left as it is; Probe says whether
// it works.
func Install(ctx context.Context, r execx.Runner, dir, remote string, keepSSH bool) (Setup, error) {
	s := Setup{Remote: remote}
	current, err := remoteURL(ctx, r, dir, remote)
	if err != nil {
		return s, err
	}
	s.Transport = Classify(current)

	if s.Transport == TransportSSH && !keepSSH {
		if https, ok := GitHubHTTPS(current); ok {
			if _, err := git(ctx, r, dir, nil, "remote", "set-url", remote, https); err != nil {
				return s, fmt.Errorf("gitcred: move %s to HTTPS: %w", remote, err)
			}
			s.From, s.To, s.Transport = current, https, TransportHTTPS
			current = https
		}
	}
	if s.Transport != TransportHTTPS || !isGitHubHTTPS(current) {
		return s, nil
	}

	// An empty value first resets the list a global or system config built,
	// so a keychain helper holding a stale password is not asked first.
	// replace-all then add keeps a second install from stacking helpers.
	if _, err := git(ctx, r, dir, nil, "config", "--local", "--replace-all", helperKey, ""); err != nil {
		return s, fmt.Errorf("gitcred: configure the credential helper: %w", err)
	}
	if _, err := git(ctx, r, dir, nil, "config", "--local", "--add", helperKey, helper); err != nil {
		return s, fmt.Errorf("gitcred: configure the credential helper: %w", err)
	}
	s.Helper = true
	return s, nil
}

func isGitHubHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), "github.com")
}

// ProbeVerdict is what a dry-run notes push established.
type ProbeVerdict string

const (
	// ProbeOK: the box can push refs/notes/warden unattended.
	ProbeOK ProbeVerdict = "ok"
	// ProbeNeedsAgent: it can, but only through this shell's SSH agent,
	// which a scheduled box cannot count on.
	ProbeNeedsAgent ProbeVerdict = "needs-agent"
	// ProbeFailed: it cannot.
	ProbeFailed ProbeVerdict = "failed"
	// ProbeNoRemote: there is no such remote to push to.
	ProbeNoRemote ProbeVerdict = "no-remote"
)

// ProbeResult is a probe's verdict with what was tried.
type ProbeResult struct {
	Verdict   ProbeVerdict
	Remote    string
	URL       string
	Transport Transport
	// Detail is git's own last word when the push did not get through.
	Detail string
}

// Probe dry-runs the push warden makes after a passing gate, the way a
// scheduled box makes it: no terminal, no askpass, no SSH agent, ssh in
// BatchMode. Nothing is written to the remote. When that fails over SSH and
// this shell has an agent, the push is tried once more with it, so the answer
// can say the agent is the difference.
func Probe(ctx context.Context, r execx.Runner, dir, remote string) ProbeResult {
	res := ProbeResult{Remote: remote}
	current, err := remoteURL(ctx, r, dir, remote)
	if err != nil {
		res.Verdict, res.Detail = ProbeNoRemote, err.Error()
		return res
	}
	res.URL, res.Transport = current, Classify(current)

	refspec := notesRef + ":" + notesRef
	if _, err := git(ctx, r, dir, nil, "rev-parse", "--verify", "--quiet", notesRef); err != nil {
		// No note yet: a commit stands in for it. A dry run checks the
		// credential the same way, and creates nothing.
		refspec = "HEAD:" + notesRef
	}

	sshCommand := baseSSHCommand(ctx, r, dir)
	agent := os.Getenv("SSH_AUTH_SOCK")
	detail, ok := dryRunPush(ctx, r, dir, remote, refspec, unattendedEnv(sshCommand, ""))
	switch {
	case ok:
		res.Verdict = ProbeOK
	case res.Transport == TransportSSH && agent != "":
		res.Detail = detail
		res.Verdict = ProbeFailed
		if _, withAgent := dryRunPush(ctx, r, dir, remote, refspec, unattendedEnv(sshCommand, agent)); withAgent {
			res.Verdict = ProbeNeedsAgent
		}
	default:
		res.Verdict, res.Detail = ProbeFailed, detail
	}
	return res
}

// notesRef is warden's notes ref, the one a box publishes.
const notesRef = "refs/notes/warden"

// dryRunPush reports whether the push authenticated. A push the remote
// rejected for its content — notes that diverged — still authenticated, and
// git says so with a "To <url>" line; its credential question is answered.
func dryRunPush(ctx context.Context, r execx.Runner, dir, remote, refspec string, env []string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	res, err := git(ctx, r, dir, env, "push", "--dry-run", "--porcelain", "--no-verify", remote, refspec)
	if err == nil {
		return "", true
	}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		if strings.HasPrefix(line, "To ") {
			return "", true
		}
	}
	return lastLine(res.Stderr, err), false
}

// unattendedEnv is this process's environment as a schedule would run git:
// nothing can prompt, and the agent is present only when given.
func unattendedEnv(sshCommand, agent string) []string {
	env := make([]string, 0, len(os.Environ())+6)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "SSH_AUTH_SOCK", "GIT_SSH_COMMAND", "GIT_TERMINAL_PROMPT", "GIT_ASKPASS",
			"SSH_ASKPASS", "SSH_ASKPASS_REQUIRE", "GCM_INTERACTIVE", "DISPLAY":
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"SSH_ASKPASS_REQUIRE=never",
		"GIT_SSH_COMMAND="+sshCommand+" -o BatchMode=yes",
	)
	if agent != "" {
		env = append(env, "SSH_AUTH_SOCK="+agent)
	}
	return env
}

// baseSSHCommand is the ssh git would run: the environment's, then the
// repository's core.sshCommand, then plain ssh. The probe adds BatchMode to
// it rather than replacing it, so a deploy key named there is still used.
func baseSSHCommand(ctx context.Context, r execx.Runner, dir string) string {
	if v := strings.TrimSpace(os.Getenv("GIT_SSH_COMMAND")); v != "" {
		return v
	}
	if res, err := git(ctx, r, dir, nil, "config", "core.sshCommand"); err == nil && res.Output() != "" {
		return res.Output()
	}
	return "ssh"
}

func remoteURL(ctx context.Context, r execx.Runner, dir, remote string) (string, error) {
	res, err := git(ctx, r, dir, nil, "remote", "get-url", "--push", remote)
	if err != nil {
		return "", fmt.Errorf("gitcred: no remote %q in %s: %w", remote, dir, err)
	}
	return res.Output(), nil
}

func git(ctx context.Context, r execx.Runner, dir string, env []string, args ...string) (execx.Result, error) {
	return r.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir, Env: env})
}

func lastLine(stderr string, err error) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" && !strings.HasPrefix(l, "fatal: Could not read from remote") &&
			!strings.HasPrefix(l, "Please make sure") && !strings.HasPrefix(l, "and the repository exists") {
			return l
		}
	}
	return err.Error()
}
