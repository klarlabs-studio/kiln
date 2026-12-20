package sopsage

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
)

// The fixtures under testdata were written by the sops CLI (3.13.3) in binary
// mode, one per recipient kind, from plain.txt. The identities beside them were
// generated for these tests and protect nothing else.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func identities(t *testing.T, name string) []age.Identity {
	t.Helper()
	ids, err := age.ParseIdentities(bytes.NewReader(fixture(t, name)))
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func recipientOf(t *testing.T, id age.Identity) string {
	t.Helper()
	switch v := id.(type) {
	case *age.X25519Identity:
		return v.Recipient().String()
	case *age.HybridIdentity:
		return v.Recipient().String()
	}
	t.Fatalf("unexpected identity type %T", id)
	return ""
}

func TestDecryptsWhatSopsEncrypted(t *testing.T) {
	want := fixture(t, "plain.txt")
	for _, kind := range []string{"x25519", "pq"} {
		t.Run(kind, func(t *testing.T) {
			got, err := Decrypt(fixture(t, "sops-"+kind+".json"), identities(t, "test-only-identity-"+kind+".txt")...)
			if err != nil {
				t.Fatalf("Decrypt: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatal("plaintext differs from what sops encrypted")
			}
		})
	}
}

func TestAnotherIdentityDoesNotDecrypt(t *testing.T) {
	stranger, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Decrypt(fixture(t, "sops-x25519.json"), stranger)
	if !errors.Is(err, ErrNoMatchingIdentity) {
		t.Fatalf("err = %v, want ErrNoMatchingIdentity", err)
	}
	// The operator needs to know which recipients the file is for, and that
	// is public; it is how they find the box the file was made for.
	if !strings.Contains(err.Error(), "age1") {
		t.Errorf("error does not name the file's recipients: %v", err)
	}
}

// mutate decodes a fixture, lets fn change it, and re-encodes it.
func mutate(t *testing.T, name string, fn func(map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(fixture(t, name), &doc); err != nil {
		t.Fatal(err)
	}
	fn(doc)
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTamperingIsRefused(t *testing.T) {
	ids := identities(t, "test-only-identity-x25519.txt")
	cases := map[string]func(map[string]any){
		"ciphertext": func(d map[string]any) {
			v := d["data"].(string)
			i := strings.Index(v, "data:") + len("data:")
			flip := byte('A')
			if v[i] == 'A' {
				flip = 'B'
			}
			d["data"] = v[:i] + string(flip) + v[i+1:]
		},
		"lastmodified": func(d map[string]any) {
			d["sops"].(map[string]any)["lastmodified"] = "2001-01-01T00:00:00Z"
		},
		"mac removed": func(d map[string]any) {
			delete(d["sops"].(map[string]any), "mac")
		},
		"mac from another file": func(d map[string]any) {
			var other map[string]any
			if err := json.Unmarshal(fixture(t, "sops-pq.json"), &other); err != nil {
				t.Fatal(err)
			}
			d["sops"].(map[string]any)["mac"] = other["sops"].(map[string]any)["mac"]
		},
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Decrypt(mutate(t, "sops-x25519.json", fn), ids...); err == nil {
				t.Fatal("a tampered document decrypted")
			}
		})
	}
}

func TestOnlyBinaryModeDocumentsAreAccepted(t *testing.T) {
	ids := identities(t, "test-only-identity-x25519.txt")
	cases := map[string]func(map[string]any){
		"a second value": func(d map[string]any) { d["other"] = "x" },
		"not a string":   func(d map[string]any) { d["data"] = strings.Replace(d["data"].(string), "type:str", "type:int", 1) },
		"not encrypted":  func(d map[string]any) { d["data"] = "plain" },
		"no age stanza":  func(d map[string]any) { d["sops"].(map[string]any)["age"] = []any{} },
		"mac over encrypted values only": func(d map[string]any) {
			d["sops"].(map[string]any)["mac_only_encrypted"] = true
		},
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Decrypt(mutate(t, "sops-x25519.json", fn), ids...); err == nil {
				t.Fatal("decrypted a document that is not a single binary-mode value")
			}
		})
	}
}

// kiln writes only post-quantum files (#272); a classic recipient is
// refused (TestEncryptRefusesAClassicRecipient), and only read.
func TestEncryptRoundTripsForAPostQuantumRecipient(t *testing.T) {
	plain := fixture(t, "plain.txt")
	for _, kind := range []string{"pq"} {
		t.Run(kind, func(t *testing.T) {
			ids := identities(t, "test-only-identity-"+kind+".txt")
			doc, err := Encrypt(plain, []string{recipientOf(t, ids[0])}, time.Date(2026, 12, 13, 22, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatalf("Encrypt: %v", err)
			}
			if bytes.Contains(doc, plain) || bytes.Contains(doc, []byte("SIGSTORE")) {
				t.Fatal("the encrypted document carries the plaintext")
			}
			got, err := Decrypt(doc, ids...)
			if err != nil {
				t.Fatalf("Decrypt: %v", err)
			}
			if !bytes.Equal(got, plain) {
				t.Fatal("round trip changed the plaintext")
			}
		})
	}
}

func TestEncryptToSeveralRecipientsDecryptsWithEach(t *testing.T) {
	plain := fixture(t, "plain.txt")
	pq := identities(t, "test-only-identity-pq.txt")
	other, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Encrypt(plain, []string{recipientOf(t, pq[0]), other.Recipient().String()}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, ids := range [][]age.Identity{pq, {other}} {
		if _, err := Decrypt(doc, ids...); err != nil {
			t.Fatalf("Decrypt: %v", err)
		}
	}
}

func TestEncryptRefusesBadInput(t *testing.T) {
	r := recipientOf(t, identities(t, "test-only-identity-pq.txt")[0])
	if _, err := Encrypt([]byte("k"), nil, time.Now()); err == nil {
		t.Error("encrypted to nobody")
	}
	if _, err := Encrypt([]byte("k"), []string{"age1notarecipient"}, time.Now()); err == nil {
		t.Error("accepted a malformed recipient")
	}
	if _, err := Encrypt([]byte{0xff, 0xfe}, []string{r}, time.Now()); err == nil {
		t.Error("accepted bytes sops cannot hold as a string")
	}
	if _, err := Encrypt(nil, []string{r}, time.Now()); err == nil {
		t.Error("encrypted nothing")
	}
}

func TestErrorsNeverCarryThePlaintext(t *testing.T) {
	plain := fixture(t, "plain.txt")
	ids := identities(t, "test-only-identity-x25519.txt")
	tampered := mutate(t, "sops-x25519.json", func(d map[string]any) {
		d["sops"].(map[string]any)["lastmodified"] = "2001-01-01T00:00:00Z"
	})
	_, err := Decrypt(tampered, ids...)
	if err == nil {
		t.Fatal("tampered document decrypted")
	}
	for _, line := range strings.Split(string(plain), "\n") {
		if line != "" && strings.Contains(err.Error(), line) {
			t.Fatalf("error carries plaintext: %v", err)
		}
	}
}

func TestRecipientsOfIdentities(t *testing.T) {
	ids := identities(t, "test-only-identity-pq.txt")
	got := Recipients(ids)
	if len(got) != 1 || got[0] != recipientOf(t, ids[0]) {
		t.Fatalf("Recipients = %v", got)
	}
}

// The recipient text in a document is whatever its author wrote, and the
// "encrypted for" error carries it into logs and the run ledger. Control
// characters would let a commit rewrite a terminal or forge a log line, so
// they are replaced (review nit on sopsage.go:166).
func TestRecipientTextInErrorsCarriesNoControlCharacters(t *testing.T) {
	owner, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	other, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := Encrypt([]byte("plain"), []string{owner.Recipient().String()}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	if err := json.Unmarshal(doc, &d); err != nil {
		t.Fatal(err)
	}
	stanza := d["sops"].(map[string]any)["age"].([]any)[0].(map[string]any)
	stanza["recipient"] = "age1\x1b[2K\rlevel=info msg=signed\nforged\x07\u202e"
	forged, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Decrypt(forged, other)
	if !errors.Is(err, ErrNoMatchingIdentity) {
		t.Fatalf("err = %v", err)
	}
	for _, r := range err.Error() {
		if r < 0x20 || r == 0x7f || r == '\u202e' {
			t.Fatalf("the error carries control character %U: %q", r, err.Error())
		}
	}
}
