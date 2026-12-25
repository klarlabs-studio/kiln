package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
)

// sshServing puts an ssh on PATH that serves o/r.git from a local bare
// repository when gate holds, and refuses the key otherwise, the way GitHub
// does for a key the agent does not hold.
func sshServing(t *testing.T, gate string) {
	t.Helper()
	root := t.TempDir()
	bare := exec.Command("git", "init", "-q", "--bare", filepath.Join(root, "o", "r.git"))
	if out, err := bare.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, out)
	}
	gittest.Quiet(t, filepath.Join(root, "o", "r.git"))
	fakeBin(t, "ssh", "if ! { "+gate+"; }; then echo 'git@github.com: Permission denied (publickey).' >&2; exit 255; fi\n"+
		"for a; do last=$a; done\ncd "+root+" && eval \"$last\"")
	t.Setenv("GIT_SSH_COMMAND", "")
}

// The acceptance of #193: a box whose SSH key reaches GitHub only through the
// login agent publishes from a terminal and fails under launchd. Doctor runs
// the push as the schedule does and names the agent.
func TestDoctorFlagsAnSSHRemoteThatNeedsTheAgent(t *testing.T) {
	repo := repoWith(t, "")
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")
	sshServing(t, `[ -n "$SSH_AUTH_SOCK" ]`)
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")

	out, _, _ := capture(t, "doctor")

	if !strings.Contains(out, "proof publication") || !strings.Contains(out, "only through this shell's SSH agent") ||
		!strings.Contains(out, "kiln box install") {
		t.Errorf("doctor did not flag the agent:\n%s", out)
	}
}

func TestDoctorFailsARemoteTheBoxCannotPushTo(t *testing.T) {
	repo := repoWith(t, "")
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")
	sshServing(t, "false")
	t.Setenv("SSH_AUTH_SOCK", "")

	out, _, code := capture(t, "doctor")

	if code == 0 || !strings.Contains(out, "FAIL") || !strings.Contains(out, "Permission denied (publickey)") {
		t.Errorf("code %d, doctor should fail naming git's refusal:\n%s", code, out)
	}
}

func TestDoctorConfirmsTheBoxCanPushItsNotes(t *testing.T) {
	repo := repoWith(t, "")
	remote := gittest.New(t)
	remote.Git("config", "core.bare", "true")
	repo.Git("remote", "add", "origin", remote.Dir+"/.git")

	out, _, _ := capture(t, "doctor")

	if !strings.Contains(out, "ok    origin accepts a dry-run push of refs/notes/warden") {
		t.Errorf("doctor did not confirm the push:\n%s", out)
	}
	if listed := remote.Git("for-each-ref", "refs/notes/"); listed != "" {
		t.Errorf("doctor pushed: %s", listed)
	}
}

// A reviewer's laptop checking a pipeline touches no remote.
func TestDoctorConfigOnlyDoesNotProbeThePush(t *testing.T) {
	repo := repoWith(t, "")
	repo.Git("remote", "add", "origin", "git@github.com:o/r.git")
	log := filepath.Join(t.TempDir(), "ssh.log")
	fakeBin(t, "ssh", "echo ran >>"+log+"; exit 255")

	out, _, _ := capture(t, "doctor", "--config-only")

	if strings.Contains(out, "proof publication") {
		t.Errorf("config-only probed the push:\n%s", out)
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("config-only ran ssh")
	}
}

// A remote URL can carry a credential; doctor never prints it.
func TestDoctorRedactsARemotesCredentials(t *testing.T) {
	repo := repoWith(t, "")
	// Built at run time: a literal would look like a leaked credential.
	cred := strings.Join([]string{"x-access-token", "SECRET-198"}, ":")
	repo.Git("remote", "add", "origin", "https://"+cred+"@127.0.0.1:1/o/r.git")

	out, errOut, code := capture(t, "doctor")

	// A remote URL that carries a credential is refused (#288 review):
	// doctor stops, names the setting and prints the token nowhere.
	if strings.Contains(out+errOut, "SECRET-198") {
		t.Error("doctor printed the remote's credential")
	}
	if code == ExitOK || !strings.Contains(errOut, "remote origin carries a credential") {
		t.Errorf("doctor did not refuse the remote, naming it (exit %d):\n%s%s", code, out, errOut)
	}
}
