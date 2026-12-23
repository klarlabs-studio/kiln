package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// inheritedFP and anotherFP are SSH key fingerprints, in ssh-keygen's form.
var (
	inheritedFP = "SHA256:" + strings.Repeat("I", 43)
	anotherFP   = "SHA256:" + strings.Repeat("Z", 43)
)

// signingWarden is a warden stub whose `key show` prints fingerprint, as
// warden prints the key it would sign the checkout's gate with: its
// effective configuration, extends: resolved (#252). "" prints nothing.
func signingWarden(t *testing.T, fingerprint string) string {
	t.Helper()
	show := "exit 1"
	if fingerprint != "" {
		show = "echo 'fingerprint: " + fingerprint + "'; echo 'public key:  ssh-ed25519 AAAA'; exit 0"
	}
	return fakeBin(t, "warden-signs", `if [ "$1" = key ] && [ "$2" = show ]; then `+show+`; fi
`+passingWarden)
}

// #246 review: a repository whose gate signs with an SSH key, on a box that
// names no SSH signer for the source summary, ships summaries a consumer
// pinning that key rejects. Doctor says so, and it asks warden which key the
// gate signs with rather than reading .warden.yaml itself: a signer
// inherited through extends: counts (#252).
func TestDoctorWarnsWhenTheSummarySignerDiffersFromTheGates(t *testing.T) {
	repoWith(t, "")
	// The checkout's own file names no signer; its base does (extends:).
	t.Setenv("KILN_WARDEN", signingWarden(t, inheritedFP))
	t.Setenv("KILN_WARDEN_SIGNER", "")
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "KILN_WARDEN_SIGNER=ssh") || !strings.Contains(out, inheritedFP) {
		t.Errorf("no warning about the summary signer naming the gate's key:\n%s", out)
	}

	key := gateKey(t)
	t.Setenv("KILN_WARDEN_SIGNER", "ssh")
	t.Setenv("KILN_WARDEN_SSH_KEY", key)
	t.Setenv("KILN_WARDEN", signingWarden(t, fingerprintOf(t, key)))
	out, _, _ = capture(t, "doctor")
	if strings.Contains(out, "KILN_WARDEN_SIGNER=ssh") || strings.Contains(out, "differs") {
		t.Errorf("warned with the gate's own key named:\n%s", out)
	}
	if !strings.Contains(out, fingerprintOf(t, key)) {
		t.Errorf("doctor does not name the key's fingerprint:\n%s", out)
	}
}

// The reverse misread (#252): the checkout's .warden.yaml says ssh, but the
// configuration warden resolves (a child overriding its base, a key warden
// cannot use) signs with warden's own key. The box signing with its own key
// too is right, and doctor does not warn.
func TestDoctorDoesNotTrustTheCheckoutsFileOverWarden(t *testing.T) {
	repo := repoWith(t, "")
	repo.Write(".warden.yaml", "signing:\n  signer: ssh\n  ssh_key: ~/.ssh/gate\n")
	t.Setenv("KILN_WARDEN", signingWarden(t, "139e6eb9e2611c76"))
	t.Setenv("KILN_WARDEN_SIGNER", "")
	out, _, _ := capture(t, "doctor")
	if strings.Contains(out, "KILN_WARDEN_SIGNER=ssh") {
		t.Errorf("warned on the file's word, not warden's:\n%s", out)
	}
}

// The box names an SSH key, and the gate signs with another one.
func TestDoctorWarnsWhenTheGateSignsWithAnotherSSHKey(t *testing.T) {
	repoWith(t, "")
	key := gateKey(t)
	t.Setenv("KILN_WARDEN_SIGNER", "ssh")
	t.Setenv("KILN_WARDEN_SSH_KEY", key)
	t.Setenv("KILN_WARDEN", signingWarden(t, anotherFP))
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, anotherFP) || !strings.Contains(out, fingerprintOf(t, key)) {
		t.Errorf("no warning naming both keys:\n%s", out)
	}
}

// A warden that cannot say which key it signs with is said, not read as a
// match.
func TestDoctorSaysWhenWardenCannotNameTheGatesKey(t *testing.T) {
	repoWith(t, "")
	t.Setenv("KILN_WARDEN", signingWarden(t, ""))
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "cannot tell which key the gate signs with") {
		t.Errorf("doctor is silent about the unknown gate key:\n%s", out)
	}
}

// fingerprintOf is the SHA256 fingerprint of the key gateKey wrote.
func fingerprintOf(t *testing.T, key string) string {
	t.Helper()
	raw, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	return ssh.FingerprintSHA256(pub)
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

// TestDoctorReadsAnInheritedSignerWithARealWarden: the case #252 was filed
// for, against a real warden. The checkout's .warden.yaml names no signer and
// extends a base that signs with an SSH key; doctor names that key.
// Opt-in: KILN_TEST_WARDEN names the warden binary.
func TestDoctorReadsAnInheritedSignerWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	repo := repoWith(t, "")
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())
	t.Setenv("KILN_WARDEN", bin)
	t.Setenv("KILN_WARDEN_SIGNER", "")
	key := filepath.Join(t.TempDir(), "gate")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, out)
	}
	repo.Write("ci/warden-base.yaml", "signing:\n  signer: ssh\n  ssh_key: "+key+"\n")
	repo.Write(".warden.yaml", "extends: ci/warden-base.yaml\nhooks: { pre_push: true }\nsteps: { pre_push: [lint] }\ncommands: { lint: \"true\" }\nrules: []\n")

	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "KILN_WARDEN_SIGNER=ssh") || !strings.Contains(out, fingerprintOf(t, key)) {
		t.Errorf("doctor missed the signer the base names:\n%s", out)
	}
}
