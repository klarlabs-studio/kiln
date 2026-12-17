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
	cases := []struct {
		name     string
		key, id  string
		wantErr  bool
		contains string
	}{
		{"both", "sops://.kiln/signing/cosign.key.sops.json", "keychain:armada", false, ""},
		{"neither", "", "", false, ""},
		{"a path key alone", "cosign.key", "", false, ""},
		{"sops key without identity", "sops://.kiln/signing/cosign.key.sops.json", "", true, "KILN_SIGNING_IDENTITY"},
		{"identity without sops key", "k8s://signing/cosign-key", "keychain:armada", true, "sops://"},
		{"identity, keyless", "", "keychain:armada", true, "sops://"},
		{"absolute path", "sops:///etc/cosign.key", "keychain:armada", true, "relative"},
		{"escapes the repo", "sops://../x.json", "keychain:armada", true, "leaves"},
		{"not a keychain ref", "sops://k.json", "file:/id.txt", true, "keychain:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Env{CosignKey: tc.key, SigningIdentity: tc.id}.validateRepositoryKey()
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
	if got := Load().SigningIdentity; got != "keychain:armada" {
		t.Fatalf("SigningIdentity = %q", got)
	}
}
