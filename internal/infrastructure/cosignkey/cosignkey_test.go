package cosignkey

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
)

// The fixtures were written by `cosign generate-key-pair` (v3.1.6) with an
// empty password, for these tests only.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestReadsAKeyCosignWrote(t *testing.T) {
	priv, err := Decrypt(fixture(t, "test-only-cosign.key"), nil)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	pub, err := PublicPEM(priv)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.TrimSpace(pub), bytes.TrimSpace(fixture(t, "test-only-cosign.pub"))) {
		t.Fatalf("derived public key differs from cosign's:\n%s", pub)
	}
}

func TestGenerateRoundTripsAndSigns(t *testing.T) {
	privPEM, pubPEM, err := Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	// Built from parts: a literal key header reads as a committed key to a
	// scanner (#156).
	if !bytes.HasPrefix(privPEM, []byte("-----BEGIN "+"ENCRYPTED SIGSTORE "+"PRIVATE KEY-----")) {
		t.Fatalf("private key is not in cosign's format: %.40s", privPEM)
	}
	priv, err := Decrypt(privPEM, nil)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	again, err := PublicPEM(priv)
	if err != nil || !bytes.Equal(again, pubPEM) {
		t.Fatalf("public key does not match the private key (%v)", err)
	}
	sum := sha256.Sum256([]byte("artifact"))
	sig, err := ecdsa.SignASN1(rand.Reader, priv, sum[:])
	if err != nil || !ecdsa.VerifyASN1(&priv.PublicKey, sum[:], sig) {
		t.Fatalf("the generated key does not sign (%v)", err)
	}
}

func TestAWrongPasswordOrTamperingIsRefused(t *testing.T) {
	if _, err := Decrypt(fixture(t, "test-only-cosign.key"), []byte("not-empty")); err == nil {
		t.Error("decrypted with the wrong password")
	}
	key := fixture(t, "test-only-cosign.key")
	// Inside the base64 body, past the header and any preamble.
	key[bytes.Index(key, []byte("-----\n"))+60] ^= 1
	if _, err := Decrypt(key, nil); err == nil {
		t.Error("decrypted a modified key")
	}
	if _, err := Decrypt([]byte("-----BEGIN PUBLIC KEY-----\nAA==\n-----END PUBLIC KEY-----\n"), nil); err == nil {
		t.Error("treated a public key as a private one")
	}
}

func TestFingerprintIsStable(t *testing.T) {
	pub := fixture(t, "test-only-cosign.pub")
	a, err := Fingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Fingerprint(append([]byte("\n"), pub...))
	if a != b || len(a) != len("sha256:")+64 {
		t.Fatalf("Fingerprint = %q, %q", a, b)
	}
}
