package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// #246 review: a repository whose gate signs with an SSH key, on a box that
// names no SSH signer for the source summary, ships summaries a consumer
// pinning that key rejects. Doctor says so.
func TestDoctorWarnsWhenTheSummarySignerDiffersFromTheGates(t *testing.T) {
	repo := repoWith(t, "")
	t.Setenv("KILN_WARDEN_SIGNER", "")
	repo.Write(".warden.yaml", "signing:\n  signer: ssh\n  ssh_key: ~/.ssh/gate\n")
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "KILN_WARDEN_SIGNER=ssh") {
		t.Errorf("no warning about the summary signer:\n%s", out)
	}

	t.Setenv("KILN_WARDEN_SIGNER", "ssh")
	t.Setenv("KILN_WARDEN_SSH_KEY", gateKey(t))
	out, _, _ = capture(t, "doctor")
	if strings.Contains(out, "KILN_WARDEN_SIGNER=ssh") {
		t.Errorf("warned with the ssh signer named:\n%s", out)
	}
	if !strings.Contains(out, "SHA256:") {
		t.Errorf("doctor does not name the key's fingerprint:\n%s", out)
	}
}

// Review of #246, N1: a mistyped KILN_WARDEN_SSH_KEY, or a key with no .pub
// beside it, makes warden sign with its own key without a word. Doctor
// never reports that box healthy.
func TestDoctorFailsAnSSHSignerWardenCannotUse(t *testing.T) {
	repoWith(t, "")
	key := gateKey(t)
	if err := os.Remove(key + ".pub"); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"a mistyped path": filepath.Join(filepath.Dir(key), "gaet"),
		"no public key":   key,
	} {
		t.Setenv("KILN_WARDEN_SIGNER", "ssh")
		t.Setenv("KILN_WARDEN_SSH_KEY", path)
		out, _, code := capture(t, "doctor")
		if code == 0 && !strings.Contains(out, "FAIL") {
			t.Errorf("%s: doctor passed:\n%s", name, out)
		}
		if strings.Contains(out, "source summaries are signed with the SSH key") {
			t.Errorf("%s: doctor reports the key as signing:\n%s", name, out)
		}
	}
}

// gateKey writes an SSH signing key and its .pub, as ssh-keygen lays them out.
func gateKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "gate")
	if err := os.WriteFile(path, []byte("private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(key), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
