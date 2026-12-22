package envconfig

import (
	"strings"
	"testing"
)

const (
	sha1Hex   = "c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3"
	sha256Hex = "d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4"
)

// KILN_RETIRED_KEYS is read like KILN_TRUSTED_KEYS: comma-separated,
// operator-pinned (#323).
func TestRetiredKeysAreReadFromTheOperatorsSetting(t *testing.T) {
	t.Setenv("KILN_RETIRED_KEYS", " SHA256:a@"+sha1Hex+" , SHA256:b@"+sha256Hex+",")
	got := Load().RetiredKeys
	if len(got) != 2 || got[0] != "SHA256:a@"+sha1Hex || got[1] != "SHA256:b@"+sha256Hex {
		t.Errorf("RetiredKeys = %q", got)
	}
}

// Each entry must be fingerprint@<full commit id of last_signed>; anything
// else stops boot, naming the setting and the entry, rather than being
// dropped (warden refuses the same input with exit 2).
func TestAMalformedRetiredKeyIsRefusedAtBoot(t *testing.T) {
	for _, bad := range []string{
		"SHA256:a",                             // no bound
		"@" + sha1Hex,                          // no fingerprint
		"SHA256:a@",                            // no commit
		"SHA256:a@c3c3c3c",                     // a short id
		"SHA256:a@" + sha1Hex + "c",            // 41 characters
		"SHA256:a@" + strings.Repeat("g", 40),  // not hex
		"SHA256:a@" + strings.ToUpper(sha1Hex), // not as git writes it
		"SHA256:a@b@" + sha1Hex,                // two bounds
		"SHA256 a@" + sha1Hex,                  // a space in the fingerprint
	} {
		err := Env{RetiredKeys: []string{bad}}.Validate()
		if err == nil {
			t.Errorf("%q was accepted", bad)
			continue
		}
		if !strings.Contains(err.Error(), "KILN_RETIRED_KEYS") {
			t.Errorf("%q: the refusal does not name the setting: %v", bad, err)
		}
	}
	for _, good := range []string{"SHA256:a@" + sha1Hex, "SHA256:b@" + sha256Hex} {
		if err := (Env{RetiredKeys: []string{good}}).Validate(); err != nil {
			t.Errorf("%q refused: %v", good, err)
		}
	}
}
