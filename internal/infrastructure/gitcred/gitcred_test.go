package gitcred

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// hermetic keeps the developer's git config, agent and token out of a test.
func hermetic(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_SSH_COMMAND", "")
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv(TokenEnv, "")
}

// fakeSSH puts an ssh on PATH that serves o/r.git from a local bare
// repository when gate (a shell condition) holds, and denies the key
// otherwise. It returns the file its arguments and agent are logged to.
func fakeSSH(t *testing.T, gate string) string {
	t.Helper()
	root := t.TempDir()
	bare := exec.Command("git", "init", "-q", "--bare", filepath.Join(root, "o", "r.git"))
	if out, err := bare.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	gittest.Quiet(t, filepath.Join(root, "o", "r.git"))
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "ssh.log")
	script := "#!/bin/sh\necho \"args=$* agent=${SSH_AUTH_SOCK:-none}\" >>" + log + "\n" +
		"if ! { " + gate + "; }; then echo 'Permission denied (publickey).' >&2; exit 255; fi\n" +
		"for a; do last=$a; done\ncd " + root + " && eval \"$last\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want Transport
	}{
		{"https://github.com/o/r.git", TransportHTTPS},
		{"http://example.com/r", TransportHTTPS},
		{"git@github.com:o/r.git", TransportSSH},
		{"ssh://git@github.com/o/r.git", TransportSSH},
		{"git+ssh://git@github.com/o/r", TransportSSH},
		{"/srv/git/r.git", TransportLocal},
		{"file:///srv/git/r.git", TransportLocal},
		{"../r", TransportLocal},
		{"", TransportLocal},
	} {
		if got := Classify(tc.url); got != tc.want {
			t.Errorf("Classify(%q) = %s, want %s", tc.url, got, tc.want)
		}
	}
}

func TestGitHubHTTPS(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"git@github.com:o/r.git", "https://github.com/o/r.git", true},
		{"git@github.com:o/r", "https://github.com/o/r.git", true},
		{"ssh://git@github.com/o/r.git", "https://github.com/o/r.git", true},
		{"ssh://git@github.com:22/o/r.git", "https://github.com/o/r.git", true},
		{"git@gitlab.com:o/r.git", "", false},
		{"https://github.com/o/r.git", "", false},
		{"git@github.com:o", "", false},
	} {
		got, ok := GitHubHTTPS(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("GitHubHTTPS(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// fill asks git, through r, for the credential it would use for github.com.
func fill(t *testing.T, r execx.Runner, dir string) string {
	t.Helper()
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=")
	res, _ := r.Run(t.Context(), execx.Cmd{Name: "git", Args: []string{"credential", "fill"}, Dir: dir, Env: env,
		Stdin: strings.NewReader("protocol=https\nhost=github.com\n\n")})
	return res.Stdout
}

// shown is fill's output fit for a failure message: a developer's machine
// can answer with its real credential, which must not reach a test log.
func shown(out string) string {
	return regexp.MustCompile(`(?m)^password=.*$`).ReplaceAllString(out, "password=<redacted>")
}

func tokenIs(tok string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return tok, nil }
}

// Review of #198: the token reaches kiln's own git and nothing else. Not the
// process environment, which every trusted gate step inherits, and not any
// command that is not git.
func TestOnlyKilnsOwnGitSeesTheToken(t *testing.T) {
	hermetic(t)
	repo := gittest.New(t)
	r := WithToken(execx.NewSystem(), tokenIs("tok-198"))

	if out := fill(t, r, repo.Dir); !strings.Contains(out, "username=x-access-token\n") ||
		!strings.Contains(out, "password=tok-198\n") {
		t.Errorf("kiln's git got %q", shown(out))
	}
	if v, ok := os.LookupEnv(TokenEnv); ok && v != "" {
		t.Errorf("%s is in kiln's process environment", TokenEnv)
	}
	res, err := r.Run(t.Context(), execx.Cmd{Name: "sh", Args: []string{"-c", "env"}, Dir: repo.Dir})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, "tok-198") {
		t.Error("a command that is not git got the token")
	}
	// git run without the wrapper — warden's, a gate step's — does not get
	// kiln's token (it may get the operator's own, as it always could).
	if out := fill(t, execx.NewSystem(), repo.Dir); strings.Contains(out, "tok-198") {
		t.Error("unwrapped git got kiln's token")
	}
}

// Fleet mode builds box after box in one process. A box with no token, or
// whose App token could not be minted, must not answer with another's.
func TestABoxWithoutATokenDoesNotUseAnInheritedOne(t *testing.T) {
	hermetic(t)
	t.Setenv(TokenEnv, "box-a-token")
	repo := gittest.New(t)

	for name, src := range map[string]func(context.Context) (string, error){
		"no token":     tokenIs(""),
		"renew failed": func(context.Context) (string, error) { return "", errors.New("app: 401") },
	} {
		if out := fill(t, WithToken(execx.NewSystem(), src), repo.Dir); strings.Contains(out, "box-a-token") {
			t.Errorf("%s: kiln's git got the inherited token: %q", name, shown(out))
		}
	}
}

// A helper configured globally — osxkeychain holding a stale password — does
// not answer kiln's git before kiln's token.
func TestKilnsGitIgnoresAnInheritedHelper(t *testing.T) {
	hermetic(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[credential]\n\thelper = \"!f() { echo username=u; echo password=stale; }; f\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	repo := gittest.New(t)

	if out := fill(t, WithToken(execx.NewSystem(), tokenIs("fresh")), repo.Dir); !strings.Contains(out, "password=fresh\n") {
		t.Errorf("credential fill = %q", shown(out))
	}
}

// A fresh install moves a GitHub SSH remote to HTTPS: fetch and push.
func TestInstallSwitchesAGitHubSSHRemoteToHTTPS(t *testing.T) {
	hermetic(t)
	repo := gittest.New(t)
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")

	got, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.From != "git@github.com:o/r.git" || got.To != "https://github.com/o/r.git" || got.Transport != TransportHTTPS {
		t.Errorf("Install = %+v", got)
	}
	for _, args := range [][]string{{"remote", "get-url", "origin"}, {"remote", "get-url", "--push", "origin"}} {
		if url := repo.Git(args...); url != "https://github.com/o/r.git" {
			t.Errorf("%v = %s", args, url)
		}
	}
	// Installing again is a no-op.
	if got, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", false); err != nil || got.From != "" {
		t.Errorf("second Install = %+v, %v", got, err)
	}
}

// A pushurl of its own would keep pushes on SSH after set-url moved the
// fetch URL: it moves too.
func TestInstallMovesASeparatePushURL(t *testing.T) {
	hermetic(t)
	repo := gittest.New(t)
	repo.Git("remote", "add", "origin", "https://github.com/o/r.git")
	repo.Git("remote", "set-url", "--push", "origin", "git@github.com:o/r.git")

	got, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", false)
	if err != nil {
		t.Fatal(err)
	}
	if url := repo.Git("remote", "get-url", "--push", "origin"); url != "https://github.com/o/r.git" {
		t.Errorf("push url = %s (Install = %+v)", url, got)
	}
}

// A global url.<ssh>.insteadOf rewrites the new HTTPS URL straight back to
// SSH. Install cannot undo the operator's global config, and must not report
// success over it.
func TestInstallRefusesWhenGitRewritesHTTPSBackToSSH(t *testing.T) {
	hermetic(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[url \"git@github.com:\"]\n\tinsteadOf = https://github.com/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	repo := gittest.New(t)
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")

	_, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", false)
	if err == nil || !strings.Contains(err.Error(), "insteadOf") {
		t.Errorf("Install = %v, want a refusal naming insteadOf", err)
	}
}

func TestInstallKeepsSSHWhenAsked(t *testing.T) {
	hermetic(t)
	repo := gittest.New(t)
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")

	got, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", true)
	if err != nil {
		t.Fatal(err)
	}
	if got.From != "" || got.Transport != TransportSSH {
		t.Errorf("Install = %+v", got)
	}
	if url := repo.Git("remote", "get-url", "origin"); url != "git@github.com:o/r.git" {
		t.Errorf("remote = %s", url)
	}
}

func TestInstallLeavesAnotherForgeAlone(t *testing.T) {
	hermetic(t)
	repo := gittest.New(t)
	repo.Git("remote", "add", "origin", "git@gitlab.com:o/r.git")

	got, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.From != "" {
		t.Errorf("Install = %+v", got)
	}
	if url := repo.Git("remote", "get-url", "origin"); url != "git@gitlab.com:o/r.git" {
		t.Errorf("remote = %s", url)
	}
}

func TestInstallWithoutTheRemoteIsAnError(t *testing.T) {
	hermetic(t)
	repo := gittest.New(t)
	if _, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", false); err == nil {
		t.Error("Install with no origin succeeded")
	}
}

// origin is a repository with one commit and a bare remote it can push to.
func origin(t *testing.T) *gittest.Repo {
	t.Helper()
	remote := gittest.New(t)
	remote.Git("config", "core.bare", "true")
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	repo.Git("remote", "add", "origin", remote.Dir+"/.git")
	return repo
}

func TestProbePushesNothingToAReachableRemote(t *testing.T) {
	hermetic(t)
	repo := origin(t)
	repo.Git("-c", "user.name=w", "-c", "user.email=w@x", "notes", "--ref=warden", "add", "-m", "ok", "HEAD")

	got := Probe(t.Context(), execx.NewSystem(), repo.Dir, "origin")
	if got.Verdict != ProbeOK {
		t.Fatalf("Probe = %+v", got)
	}
	remoteNotes := exec.Command("git", "ls-remote", "origin", "refs/notes/warden")
	remoteNotes.Dir = repo.Dir
	if out, _ := remoteNotes.Output(); len(strings.TrimSpace(string(out))) != 0 {
		t.Errorf("a dry run pushed the notes: %s", out)
	}
}

// A box that has never written a note still has to prove it could.
func TestProbeWithoutALocalNote(t *testing.T) {
	hermetic(t)
	repo := origin(t)
	if got := Probe(t.Context(), execx.NewSystem(), repo.Dir, "origin"); got.Verdict != ProbeOK {
		t.Fatalf("Probe = %+v", got)
	}
}

func TestProbeWithoutTheRemote(t *testing.T) {
	hermetic(t)
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	if got := Probe(t.Context(), execx.NewSystem(), repo.Dir, "origin"); got.Verdict != ProbeNoRemote {
		t.Fatalf("Probe = %+v", got)
	}
}

// The netrun box: its key worked from a terminal, where the agent had it, and
// failed under launchd. The probe runs as launchd does — no agent, no prompt —
// and then says the agent was the difference.
func TestProbeFlagsAnSSHRemoteThatNeedsTheAgent(t *testing.T) {
	hermetic(t)
	log := fakeSSH(t, `[ -n "$SSH_AUTH_SOCK" ]`)
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")

	got := Probe(t.Context(), execx.NewSystem(), repo.Dir, "origin")
	if got.Verdict != ProbeNeedsAgent {
		t.Fatalf("Probe = %+v, want ProbeNeedsAgent", got)
	}
	if !strings.Contains(got.Detail, "Permission denied") {
		t.Errorf("detail = %q", got.Detail)
	}
	body, _ := os.ReadFile(log)
	first := strings.SplitN(string(body), "\n", 2)[0]
	if !strings.Contains(first, "BatchMode=yes") || !strings.Contains(first, "agent=none") {
		t.Errorf("the unattended attempt ran ssh as %q, want BatchMode and no agent", first)
	}
}

func TestProbeFailsAnSSHRemoteNothingCanReach(t *testing.T) {
	hermetic(t)
	fakeSSH(t, `false`)
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")

	if got := Probe(t.Context(), execx.NewSystem(), repo.Dir, "origin"); got.Verdict != ProbeFailed {
		t.Fatalf("Probe = %+v, want ProbeFailed", got)
	}
}

// A key without a passphrase, or a deploy key named in core.sshCommand, needs
// neither: that SSH remote is fine, and the probe keeps the operator's command.
func TestProbeAcceptsAnSSHKeyThatNeedsNoAgent(t *testing.T) {
	hermetic(t)
	log := fakeSSH(t, `true`)
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")
	repo.Git("config", "core.sshCommand", "ssh -i /keys/deploy")

	if got := Probe(t.Context(), execx.NewSystem(), repo.Dir, "origin"); got.Verdict != ProbeOK {
		t.Fatalf("Probe = %+v", got)
	}
	body, _ := os.ReadFile(log)
	if !strings.Contains(string(body), "-i /keys/deploy") || !strings.Contains(string(body), "BatchMode=yes") {
		t.Errorf("ssh ran as %q", body)
	}
}

// withUserinfo builds a URL carrying a fake credential at run time, so no
// literal in this file looks like a leaked one to a secret scanner.
func withUserinfo(user, password, rest string) string {
	return "https://" + user + ":" + password + "@" + rest
}

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		withUserinfo("x-access-token", "fake-secret", "github.com/o/r.git"): "https://REDACTED@github.com/o/r.git",
		"https://github.com/o/r.git":                                        "https://github.com/o/r.git",
		"git@github.com:o/r.git":                                            "git@github.com:o/r.git",
	} {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q", in, got)
		}
	}
}

// #200 review B: a tool's words can name a remote's URL anywhere in them;
// each such URL loses its user information, and nothing else changes.
func TestRedactURLsInText(t *testing.T) {
	for in, want := range map[string]string{
		"fatal: unable to access '" + withUserinfo("x-access-token", "fake-secret", "github.com/o/r.git/") + "': 403": "fatal: unable to access 'https://REDACTED@github.com/o/r.git/': 403",
		"to " + withUserinfo("u", "p1", "a.example/x") + " and \"" + withUserinfo("v", "p2", "b.example/y") + "\"":    "to https://REDACTED@a.example/x and \"https://REDACTED@b.example/y\"",
		"ssh://git:fake-secret@host.example/r.git\nnext line":                                                         "ssh://REDACTED@host.example/r.git\nnext line",
		"https://ghp_faketoken@github.com/o/r":                                                                        "https://REDACTED@github.com/o/r",
		"no URL here, user@example.com and git@github.com:o/r.git":                                                    "no URL here, user@example.com and git@github.com:o/r.git",
		"https://github.com/o/r.git, with @ later":                                                                    "https://github.com/o/r.git, with @ later",
	} {
		if got := RedactURLsIn(in); got != want {
			t.Errorf("RedactURLsIn(%q)\n = %q\nwant %q", in, got, want)
		}
	}
}

func TestTokenVariableIsScrubbedFromAnUntrustedRun(t *testing.T) {
	if !execx.IsSecretVar(TokenEnv) {
		t.Errorf("%s reaches a fork's gate", TokenEnv)
	}
}
