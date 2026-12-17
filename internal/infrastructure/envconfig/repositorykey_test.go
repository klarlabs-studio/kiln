package envconfig

import (
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
)

// A repository key (ADR 0012) is the key reference and the identity
// reference together. Either alone is a half-done migration, and the box
// would otherwise discover it at its first tag, with an image already pushed.
func TestRepositoryKeyNeedsBothHalves(t *testing.T) {
	const key, id = "sops://.kiln/signing/cosign.key.sops.json", "keychain:armada"
	fp := "sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		name        string
		key, id, fp string
		wantErr     bool
		contains    string
	}{
		{"all three", key, id, fp, false, ""},
		{"none", "", "", "", false, ""},
		{"a path key alone", "cosign.key", "", "", false, ""},
		{"sops key without identity", key, "", fp, true, "KILN_SIGNING_IDENTITY"},
		// Review S-2: the box says which key it signs with.
		{"sops key without a pinned public key", key, id, "", true, "KILN_SIGNING_KEY_FINGERPRINT"},
		{"a malformed fingerprint", key, id, "sha256:abc", true, "KILN_SIGNING_KEY_FINGERPRINT"},
		{"identity without sops key", "k8s://signing/cosign-key", id, "", true, "sops://"},
		{"fingerprint without sops key", "k8s://signing/cosign-key", "", fp, true, "sops://"},
		{"identity, keyless", "", id, "", true, "sops://"},
		{"absolute path", "sops:///etc/cosign.key", id, fp, true, "relative"},
		{"escapes the repo", "sops://../x.json", id, fp, true, "leaves"},
		{"not a keychain ref", "sops://k.json", "file:/id.txt", fp, true, "keychain:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Env{CosignKey: tc.key, SigningIdentity: tc.id, SigningKeyFingerprint: tc.fp}.validateRepositoryKey()
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), tc.contains) {
				t.Errorf("error does not mention %q: %v", tc.contains, err)
			}
		})
	}
}

func TestAnIdentityInPlaceOfItsReferenceIsRefusedQuietly(t *testing.T) {
	err := Env{
		CosignKey: "sops://k.json",
		// Built from parts, so a scanner reading the source sees no key (#156).
		SigningIdentity: "AGE-SECRET-" + "KEY-1" + strings.Repeat("Z", 58),
	}.Validate()
	if !errors.Is(err, signingkey.ErrIdentityMaterial) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "ZZZZ") {
		t.Fatal("the error echoes the identity")
	}
}

func TestLoadReadsTheSigningIdentity(t *testing.T) {
	t.Setenv("KILN_SIGNING_IDENTITY", " keychain:armada ")
	t.Setenv("KILN_SIGNING_KEY_FINGERPRINT", " sha256:ab ")
	e := Load()
	if e.SigningIdentity != "keychain:armada" || e.SigningKeyFingerprint != "sha256:ab" {
		t.Fatalf("SigningIdentity = %q, SigningKeyFingerprint = %q", e.SigningIdentity, e.SigningKeyFingerprint)
	}
}
