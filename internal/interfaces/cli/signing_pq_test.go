package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/sopsage"
)

// sopsageTestdata is resolved when the package loads: the tests change
// directory into their repositories.
var sopsageTestdata, _ = filepath.Abs(filepath.Join("..", "..", "infrastructure", "sopsage", "testdata"))

// classicFixture is sopsage's test-only X25519 identity, or the file sops
// wrote to its recipient: not secrets (sopsage/testdata/README.md).
func classicFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(sopsageTestdata, name)) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// kiln makes only post-quantum identities (#272): --classic, which made an
// X25519 one, refuses, and stores nothing.
func TestSigningIdentityIsPostQuantumOnly(t *testing.T) {
	repoWith(t, "")
	kc := withStubKeychain(t)
	_, errOut, code := capture(t, "signing", "identity", "--box", "armada", "--classic")
	if code != ExitUsage || !strings.Contains(errOut, "post-quantum") {
		t.Fatalf("--classic: code %d, %s; want a usage refusal saying why", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(kc, "armada")); err == nil {
		t.Fatal("--classic stored an identity")
	}
	out, errOut, code := capture(t, "signing", "identity", "--box", "armada")
	if code != ExitOK || !strings.Contains(out, "recipient: age1pq1") {
		t.Fatalf("code %d: %s %s; want a post-quantum recipient", code, out, errOut)
	}
}

// init encrypts only to post-quantum recipients: a box whose identity is
// classic, or a classic --recipient, is refused before anything is written,
// with what to do instead.
func TestSigningInitRefusesClassicRecipients(t *testing.T) {
	repo := repoWith(t, "")
	kc := withStubKeychain(t)
	if err := os.WriteFile(filepath.Join(kc, "old"), classicFixture(t, "test-only-identity-x25519.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, e, code := capture(t, "signing", "identity", "--box", "armada"); code != ExitOK {
		t.Fatal(e)
	}
	classic := sopsage.Recipients(storedIdentity(t, kc, "old"))[0]
	for name, args := range map[string][]string{
		"a classic box":       {"signing", "init", "--box", "old"},
		"a classic recipient": {"signing", "init", "--box", "armada", "--recipient", classic},
	} {
		t.Run(name, func(t *testing.T) {
			_, errOut, code := capture(t, args...)
			if code == ExitOK || !strings.Contains(errOut, "post-quantum") || !strings.Contains(errOut, "kiln signing identity") {
				t.Fatalf("code %d: %s; want a refusal naming what to use", code, errOut)
			}
			noMaterial(t, errOut)
			if _, err := os.Stat(filepath.Join(repo.Dir, signingkey.DefaultPath)); err == nil {
				t.Fatal("a refused init wrote the key file")
			}
		})
	}
}

// `kiln signing reencrypt` keeps the committed key and encrypts it, under a
// fresh data key, to post-quantum recipients only: the box's own by
// default, or the --recipient ones, which is how a key moves to a new
// identity. A classic recipient is refused and nothing changes.
func TestSigningReencryptMovesTheKeyToPostQuantumRecipients(t *testing.T) {
	repo := repoWith(t, "")
	kc := withStubKeychain(t)
	for _, box := range []string{"fleet", "fleet-pq"} {
		if _, e, code := capture(t, "signing", "identity", "--box", box); code != ExitOK {
			t.Fatal(e)
		}
	}
	initPinned(t, "fleet")
	repo.Git("add", "-A")
	repo.Git("commit", "-q", "-m", "signing key")
	keyFile := filepath.Join(repo.Dir, signingkey.DefaultPath)
	pubFile := filepath.Join(repo.Dir, ".kiln/signing/cosign.pub")
	pub, _ := os.ReadFile(pubFile)
	first, _ := os.ReadFile(keyFile)

	// The box's own recipients, under a fresh data key.
	out, errOut, code := capture(t, "signing", "reencrypt", "--box", "fleet")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	noMaterial(t, out, errOut)
	again, _ := os.ReadFile(keyFile)
	if bytes.Equal(again, first) {
		t.Error("reencrypt wrote the same document: no fresh data key")
	}
	if _, err := sopsage.Decrypt(again, storedIdentity(t, kc, "fleet")...); err != nil {
		t.Fatalf("the box cannot open its re-encrypted key: %v", err)
	}

	// To another identity only.
	next := sopsage.Recipients(storedIdentity(t, kc, "fleet-pq"))[0]
	if _, e, code := capture(t, "signing", "reencrypt", "--box", "fleet", "--recipient", next); code != ExitOK {
		t.Fatal(e)
	}
	moved, _ := os.ReadFile(keyFile)
	if _, err := sopsage.Decrypt(moved, storedIdentity(t, kc, "fleet-pq")...); err != nil {
		t.Fatalf("the new identity cannot open it: %v", err)
	}
	if _, err := sopsage.Decrypt(moved, storedIdentity(t, kc, "fleet")...); err == nil {
		t.Fatal("the old identity still opens it")
	}
	if after, _ := os.ReadFile(pubFile); !bytes.Equal(after, pub) {
		t.Fatal("reencrypt changed the key")
	}

	// A classic recipient: refused, nothing written.
	if err := os.WriteFile(filepath.Join(kc, "old"), classicFixture(t, "test-only-identity-x25519.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	classic := sopsage.Recipients(storedIdentity(t, kc, "old"))[0]
	_, errOut, code = capture(t, "signing", "reencrypt", "--box", "fleet-pq", "--recipient", classic)
	if code == ExitOK || !strings.Contains(errOut, "post-quantum") {
		t.Fatalf("a classic recipient: code %d, %s", code, errOut)
	}
	if after, _ := os.ReadFile(keyFile); !bytes.Equal(after, moved) {
		t.Fatal("a refused reencrypt rewrote the key file")
	}
}

// Doctor names a committed key that is encrypted to a classic recipient:
// it can be harvested now (#272).
func TestDoctorWarnsAboutAClassicallyEncryptedKey(t *testing.T) {
	repo := repoWith(t, publishingPipeline)
	kc := withStubKeychain(t)
	t.Setenv("KILN_COSIGN_KEY", "sops://"+signingkey.DefaultPath)
	t.Setenv("KILN_SIGNING_IDENTITY", "keychain:old")
	t.Setenv("KILN_SIGNING_KEY_FINGERPRINT", "sha256:"+strings.Repeat("0", 64))
	t.Setenv("KUBECONFIG", "")
	stubTool(t, "docker")
	stubTool(t, "cosign")
	if err := os.WriteFile(filepath.Join(kc, "old"), classicFixture(t, "test-only-identity-x25519.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo.Commit("a classic key", signingkey.DefaultPath, string(classicFixture(t, "sops-x25519.json")))

	out, _, _ := capture(t, "doctor")
	if !reportHas(out, "warn", "X25519") || !strings.Contains(out, "kiln signing reencrypt") {
		t.Fatalf("doctor does not warn about the classic recipient:\n%s", out)
	}
	noMaterial(t, out)
}
