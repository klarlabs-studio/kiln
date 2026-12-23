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
// GITHUB_TOKEN or a GitHub App), and kiln publishes the note itself when
// warden's own push fails.
//
// The token reaches git commands kiln runs itself, and nothing else: WithToken
// puts it in the environment of those commands only, beside a credential
// helper given through GIT_CONFIG_*. It is never in kiln's process
// environment, because every trusted gate step inherits that, and the gate
// runs repository and dependency code that must not hold a token able to post
// statuses or push. Warden's push therefore uses only the operator's own
// credentials, as before.
package gitcred

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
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
	// Transport is how the remote is pushed to after Install.
	Transport Transport
	// From and To are the remote's push URL before and after, when Install
	// moved it from SSH to HTTPS. Both empty when it did not.
	From, To string
}

// Install moves a github.com SSH remote to HTTPS, fetch and push URL both,
// unless keepSSH. Another forge, or SSH kept on purpose, is left as it is;
// Probe says whether it works. It reads the URLs back as git resolves them
// and fails when git still pushes over SSH, which a global
// url.<ssh>.insteadOf does to any https://github.com/ URL.
func Install(ctx context.Context, r execx.Runner, dir, remote string, keepSSH bool) (Setup, error) {
	s := Setup{Remote: remote}
	push, err := remoteURL(ctx, r, dir, remote)
	if err != nil {
		return s, err
	}
	s.Transport = Classify(push)
	if s.Transport != TransportSSH || keepSSH {
		return s, nil
	}
	fetch, err := git(ctx, r, dir, nil, "remote", "get-url", remote)
	if err != nil {
		return s, fmt.Errorf("gitcred: read %s: %w", remote, err)
	}
	https, ok := GitHubHTTPS(push)
	if !ok {
		return s, nil
	}
	if fetchHTTPS, ok := GitHubHTTPS(fetch.Output()); ok {
		if _, err := git(ctx, r, dir, nil, "remote", "set-url", remote, fetchHTTPS); err != nil {
			return s, fmt.Errorf("gitcred: move %s to HTTPS: %w", remote, err)
		}
	}
	if _, err := git(ctx, r, dir, nil, "config", "--local", "--get", "remote."+remote+".pushurl"); err == nil {
		if _, err := git(ctx, r, dir, nil, "remote", "set-url", "--push", remote, https); err != nil {
			return s, fmt.Errorf("gitcred: move %s's push URL to HTTPS: %w", remote, err)
		}
	}

	now, err := remoteURL(ctx, r, dir, remote)
	if err != nil {
		return s, err
	}
	if Classify(now) != TransportHTTPS {
		return s, fmt.Errorf("gitcred: %s still pushes to %s after moving it to %s: git rewrites the URL, "+
			"most likely with a url.<ssh>.insteadOf or pushInsteadOf in your git config "+
			"(git config --show-origin --get-regexp '^url\\.'); remove it, or install with --keep-ssh",
			remote, now, https)
	}
	s.From, s.To, s.Transport = push, now, TransportHTTPS
	return s, nil
}

// WithToken returns a runner that gives git commands kiln itself runs the
// box's GitHub token, through the environment of that one command: TokenEnv,
// and a credential helper for https://github.com that answers from it, ahead
// of any helper the operator's config lists. Every other command, and every
// git a gate starts, never sees it.
//
// token is asked on every git command, so an App token renewed in between is
// the one used, and a box with none — or one whose renewal failed — gets no
// token, never one left over from another box built in the same process.
func WithToken(inner execx.Runner, token func(context.Context) (string, error)) execx.Runner {
	return tokenRunner{inner: inner, token: token}
}

type tokenRunner struct {
	inner execx.Runner
	token func(context.Context) (string, error)
}

func (t tokenRunner) LookPath(name string) (string, error) { return t.inner.LookPath(name) }

func (t tokenRunner) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	if c.Name != "git" || c.Confine != nil {
		return t.inner.Run(ctx, c)
	}
	env := c.Env
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env)+5)
	count := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, TokenEnv+"=") {
			continue
		}
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				count = n
			}
			continue
		}
		out = append(out, kv)
	}
	if tok, err := t.token(ctx); err == nil && tok != "" {
		// The empty value resets the helper list the operator's config
		// built, so a keychain helper holding a stale password is not
		// asked first.
		out = append(out, TokenEnv+"="+tok,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", count, helperKey), fmt.Sprintf("GIT_CONFIG_VALUE_%d=", count),
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", count+1, helperKey), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", count+1, helper))
		count += 2
	}
	if count > 0 {
		out = append(out, fmt.Sprintf("GIT_CONFIG_COUNT=%d", count))
	}
	c.Env = out
	return t.inner.Run(ctx, c)
}

// RedactURL drops the user information from a URL before it is printed: a
// remote configured as https://user:TOKEN@github.com/… holds a credential.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || u.Scheme == "" {
		return raw
	}
	u.User = url.User("REDACTED")
	return u.String()
}

// urlUserinfo is a URL's scheme and user information, wherever it stands in
// a text: up to the first @ before the host's path, quote or whitespace.
var urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s/?#@'"]+@`)

// RedactURLsIn is RedactURL for every URL in a tool's words, before they go
// to a log: git and warden name a remote's URL as configured, and one with
// user information holds a credential.
func RedactURLsIn(text string) string {
	return urlUserinfo.ReplaceAllString(text, "${1}REDACTED@")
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

// userinfo matches the credentials part of any URL git quotes in an error.
var userinfo = regexp.MustCompile(`://[^/@\s'"]+@`)

func lastLine(stderr string, err error) string {
	return userinfo.ReplaceAllString(lastLineRaw(stderr, err), "://REDACTED@")
}

func lastLineRaw(stderr string, err error) string {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" && !strings.HasPrefix(l, "fatal: Could not read from remote") &&
			!strings.HasPrefix(l, "Please make sure") && !strings.HasPrefix(l, "and the repository exists") {
			return l
		}
	}
	return err.Error()
}
