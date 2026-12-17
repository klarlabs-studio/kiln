package cosignkey

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"errors"
	"testing"
)

// TestGeneratedKeysUseCosignsFormat pins the envelope cosign writes, as read
// from `cosign generate-key-pair` (v3.1.6): scrypt N=65536, r=8, p=1 with a
// 32-byte salt, NaCl secretbox with a 24-byte nonce, inside an "ENCRYPTED
// SIGSTORE PRIVATE KEY" block. No cosign-written private key is committed:
// even a throwaway one is a private key in the tree. That cosign derives the
// same public key from a generated key, and signs with it, was checked by
// hand against cosign v3.1.6 (kiln #185).
func TestGeneratedKeysUseCosignsFormat(t *testing.T) {
	privPEM, _, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(privPEM)
	if block == nil || block.Type != privateType {
		t.Fatalf("block type = %v", block)
	}
	var s sealed
	if err := json.Unmarshal(block.Bytes, &s); err != nil {
		t.Fatal(err)
	}
	p := s.KDF.Params
	if s.KDF.Name != "scrypt" || p.N != 65536 || p.R != 8 || p.P != 1 || len(s.KDF.Salt) != 32 {
		t.Errorf("kdf = %+v", s.KDF)
	}
	if s.Cipher.Name != "nacl/secretbox" || len(s.Cipher.Nonce) != 24 {
		t.Errorf("cipher = %+v", s.Cipher)
	}
	// The JSON field names are cosign's; a rename here breaks cosign.
	var raw map[string]any
	if err := json.Unmarshal(block.Bytes, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"kdf", "cipher", "ciphertext"} {
		if raw[k] == nil {
			t.Errorf("no %q field", k)
		}
	}
	kdf, _ := raw["kdf"].(map[string]any)
	params, _ := kdf["params"].(map[string]any)
	for _, k := range []string{"N", "r", "p"} {
		if _, ok := params[k]; !ok {
			t.Errorf("kdf.params has no %q", k)
		}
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
	key, _, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decrypt(key, []byte("not-empty")); err == nil {
		t.Error("decrypted with the wrong password")
	}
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
	_, pub, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	a, err := Fingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Fingerprint(append([]byte("\n"), pub...))
	if a != b || len(a) != len("sha256:")+64 {
		t.Fatalf("Fingerprint = %q, %q", a, b)
	}
}

// The scrypt parameters are read from the key file, which a commit can
// replace (ADR 0012, S8). A file that asks for more work than cosign ever
// writes is refused before scrypt runs: N=2^30 would ask an operator's
// `kiln signing init --reencrypt` for a terabyte.
func TestScryptParametersBeyondCosignsAreRefused(t *testing.T) {
	privPEM, _, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(privPEM)
	for name, set := range map[string]func(*sealed){
		"N 2^30":     func(s *sealed) { s.KDF.Params.N = 1 << 30 },
		"N 2^17":     func(s *sealed) { s.KDF.Params.N = 1 << 17 },
		"r 64":       func(s *sealed) { s.KDF.Params.R = 64 },
		"p 1024":     func(s *sealed) { s.KDF.Params.P = 1024 },
		"N not pow2": func(s *sealed) { s.KDF.Params.N = 3 },
	} {
		t.Run(name, func(t *testing.T) {
			var s sealed
			if err := json.Unmarshal(block.Bytes, &s); err != nil {
				t.Fatal(err)
			}
			set(&s)
			body, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Decrypt(pem.EncodeToMemory(&pem.Block{Type: privateType, Bytes: body}), nil)
			if !errors.Is(err, ErrKDFParams) {
				t.Fatalf("err = %v, want ErrKDFParams", err)
			}
		})
	}

	// A key as Generate writes it still opens.
	if _, err := Decrypt(privPEM, nil); err != nil {
		t.Fatal(err)
	}
}
