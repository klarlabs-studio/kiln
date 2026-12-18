package envconfig

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
)

// sshKeyPair writes a private key file and its .pub beside it.
func sshKeyPair(t *testing.T) string {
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

// #246 review: the signer of the source summary is the box's setting. N1:
// an SSH key warden could not sign with is refused at start, since warden
// would fall back to its own key without a word.
func TestKilnWardenSignerIsLocalOrAnSSHKey(t *testing.T) {
	key := sshKeyPair(t)
	noPub := sshKeyPair(t)
	if err := os.Remove(noPub + ".pub"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		signer, key string
		ok          bool
	}{
		{"", "", true}, {"local", "", true}, {"ssh", key, true},
		{"ssh", "", false}, {"ssh", "relative/key", false}, {"gpg", "", false},
		{"ssh", filepath.Join(filepath.Dir(key), "mistyped"), false},
		{"ssh", noPub, false},
	} {
		e := Env{WardenSigner: tc.signer, WardenSSHKey: tc.key}
		if err := e.validateWardenSigner(); (err == nil) != tc.ok {
			t.Errorf("signer %q key %q: %v", tc.signer, tc.key, err)
		}
	}
}
