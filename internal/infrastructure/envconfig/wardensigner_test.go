package envconfig

import "testing"

// #246 review: the signer of the source summary is the box's setting.
func TestKilnWardenSignerIsLocalOrAnSSHKey(t *testing.T) {
	for _, tc := range []struct {
		signer, key string
		ok          bool
	}{
		{"", "", true}, {"local", "", true}, {"ssh", "/keys/gate", true},
		{"ssh", "", false}, {"ssh", "relative/key", false}, {"gpg", "", false},
	} {
		e := Env{WardenSigner: tc.signer, WardenSSHKey: tc.key}
		if err := e.validateWardenSigner(); (err == nil) != tc.ok {
			t.Errorf("signer %q key %q: %v", tc.signer, tc.key, err)
		}
	}
}
