package proofstatement

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"testing"
)

// signedStatement takes a shared vector's accepted statement, names
// named as its signer.publicKey, and signs it with signer, as a fresh
// envelope.
func signedStatement(t *testing.T, note []byte, named string, signer ed25519.PrivateKey) []byte {
	t.Helper()
	var env struct{ Payload string }
	if err := json.Unmarshal(note, &env); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	st["predicate"].(map[string]any)["signer"].(map[string]any)["publicKey"] = named
	payload, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(map[string]any{
		"payloadType": payloadType,
		"payload":     base64.StdEncoding.EncodeToString(payload),
		"signatures": []map[string]string{{
			"sig": base64.StdEncoding.EncodeToString(ed25519.Sign(signer, pae(payloadType, payload))),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newKey(t *testing.T, seed byte) (string, ed25519.PrivateKey) {
	t.Helper()
	s := make([]byte, ed25519.SeedSize)
	for i := range s {
		s[i] = seed
	}
	priv := ed25519.NewKeyFromSeed(s)
	return base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)), priv
}

// The statement names the key it was signed with, and that must be the
// pinned key whose signature holds: a statement that names one key and is
// signed by another, even another pinned one, is refused.
func TestTheNamedSignerIsTheKeyWhoseSignatureHolds(t *testing.T) {
	note, q := acceptedCase(t, "accept-plain")
	a, privA := newKey(t, 1)
	b, _ := newKey(t, 2)
	unpinned, _ := newKey(t, 3)

	cases := []struct {
		name  string
		named string
		keys  []string
		want  Verdict
	}{
		{"names the key that signed", a, []string{a}, Verdict{Accepted: true}},
		{"names another pinned key", b, []string{a, b}, Verdict{Reason: ReasonSigner}},
		{"names another pinned key, listed first", b, []string{b, a}, Verdict{Reason: ReasonSigner}},
		{"names a key nobody pinned", unpinned, []string{a}, Verdict{Reason: ReasonSigner}},
		{"names the key in another spelling", a[:len(a)-1] + "\n=", []string{a}, Verdict{Reason: ReasonSigner}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := q
			q.Keys = c.keys
			if got := Check(signedStatement(t, note, c.named, privA), q); got != c.want {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}

	t.Run("a retired key that covers the commit", func(t *testing.T) {
		q := q
		q.Keys = []string{b}
		q.RetiredKeys = []RetiredKey{{Key: a, Covers: true}}
		if got := Check(signedStatement(t, note, a, privA), q); !got.Accepted {
			t.Errorf("named and signed by the retired key: %+v", got)
		}
		if got := Check(signedStatement(t, note, b, privA), q); got != (Verdict{Reason: ReasonSigner}) {
			t.Errorf("signed by the retired key, naming the current one: %+v", got)
		}
	})
}
