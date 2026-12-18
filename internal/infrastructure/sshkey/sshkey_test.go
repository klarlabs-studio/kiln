package sshkey

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// writeKey lays out a signing key as ssh-keygen would: the private file and
// <key>.pub beside it. The private bytes are never parsed, only checked to be
// there and readable, so any content stands in for them.
func writeKey(t *testing.T) (path, fingerprint string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "gate signing key")
	if err := os.WriteFile(path, []byte("private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(key), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, ssh.FingerprintSHA256(key)
}

// Review of #246, N1: warden falls back to its own key, silently, when the
// SSH key it is named cannot be used. Kiln checks what warden would, so a
// mistyped path is refused where it is configured, not discovered by a
// consumer that rejects the summary.
func TestFingerprintNamesTheKeyWardenWouldSignWith(t *testing.T) {
	path, want := writeKey(t)
	for _, name := range []string{path, path + ".pub"} {
		got, err := Fingerprint(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != want {
			t.Errorf("%s: fingerprint %q, want %q", name, got, want)
		}
	}
}

func TestAKeyWardenWouldNotSignWithIsRefused(t *testing.T) {
	cases := map[string]func(t *testing.T) string{
		"no key": func(t *testing.T) string {
			path, _ := writeKey(t)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			return path
		},
		"no public key beside it": func(t *testing.T) string {
			path, _ := writeKey(t)
			if err := os.Remove(path + ".pub"); err != nil {
				t.Fatal(err)
			}
			return path
		},
		"an unreadable key": func(t *testing.T) string {
			path, _ := writeKey(t)
			if err := os.Chmod(path, 0o000); err != nil {
				t.Fatal(err)
			}
			return path
		},
		"a directory": func(t *testing.T) string {
			path, _ := writeKey(t)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return path
		},
		"a public key that is not one": func(t *testing.T) string {
			path, _ := writeKey(t)
			if err := os.WriteFile(path+".pub", []byte("not a key\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		},
		"a relative path": func(t *testing.T) string { return "keys/gate" },
		"nothing":         func(t *testing.T) string { return "" },
	}
	if os.Geteuid() == 0 {
		delete(cases, "an unreadable key") // root reads it anyway
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			path := mk(t)
			fp, err := Fingerprint(path)
			if err == nil {
				t.Fatalf("accepted %q as %s", path, fp)
			}
			if path != "" && !strings.Contains(err.Error(), strings.TrimSuffix(path, ".pub")) {
				t.Errorf("error %q does not name the key", err)
			}
		})
	}
}
