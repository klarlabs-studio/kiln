package gitcred

import (
	"os"
	"os/exec"
	"path/filepath"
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

// fill asks git for the credential it would use for github.com.
func fill(t *testing.T, dir string, env ...string) string {
	t.Helper()
	cmd := exec.Command("git", "credential", "fill")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), append([]string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS="}, env...)...)
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	out, _ := cmd.Output()
	return string(out)
}

// A fresh install moves a GitHub SSH remote to HTTPS, and git then finds the
// password in kiln's variable and nowhere else: no agent, no prompt.
func TestInstallSwitchesAGitHubSSHRemoteToTheTokenHelper(t *testing.T) {
	hermetic(t)
	repo := gittest.New(t)
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")

	got, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.From != "git@github.com:o/r.git" || got.To != "https://github.com/o/r.git" || !got.Helper {
		t.Errorf("Install = %+v", got)
	}
	if url := repo.Git("remote", "get-url", "origin"); url != "https://github.com/o/r.git" {
		t.Errorf("remote = %s", url)
	}
	if out := fill(t, repo.Dir, TokenEnv+"=tok-123"); !strings.Contains(out, "username=x-access-token\n") ||
		!strings.Contains(out, "password=tok-123\n") {
		t.Errorf("credential fill with the token = %q", out)
	}
	// Without the variable — a fork's scrubbed gate — the helper says
	// nothing, and with prompts off git gives up rather than asking.
	if out := fill(t, repo.Dir); strings.Contains(out, "password=") {
		t.Errorf("credential fill without the token = %q", out)
	}

	// Installing twice leaves one helper, not two.
	if _, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", false); err != nil {
		t.Fatal(err)
	}
	helpers := repo.Git("config", "--local", "--get-regexp", `^credential\.`)
	if n := len(strings.Split(helpers, "\n")); n != 2 || strings.Count(helpers, "!f()") != 1 { // the reset and kiln's
		t.Errorf("helpers after two installs = %q", helpers)
	}
}

// Another helper configured globally — osxkeychain holding a stale password —
// must not answer before kiln's.
func TestInstallOverridesAnInheritedHelper(t *testing.T) {
	hermetic(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[credential]\n\thelper = \"!f() { echo password=stale; }; f\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	repo := gittest.New(t)
	repo.Git("remote", "add", "origin", "https://github.com/o/r.git")

	got, err := Install(t.Context(), execx.NewSystem(), repo.Dir, "origin", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.From != "" || !got.Helper {
		t.Errorf("Install = %+v, want the helper and no remote change", got)
	}
	if out := fill(t, repo.Dir, TokenEnv+"=fresh"); !strings.Contains(out, "password=fresh\n") {
		t.Errorf("credential fill = %q", out)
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
	if got.From != "" || got.Helper || got.Transport != TransportSSH {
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
	if got.From != "" || got.Helper {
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

func TestTokenVariableIsScrubbedFromAnUntrustedRun(t *testing.T) {
	if !execx.IsSecretVar(TokenEnv) {
		t.Errorf("%s reaches a fork's gate", TokenEnv)
	}
}
