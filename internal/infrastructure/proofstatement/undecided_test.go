package proofstatement

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"testing"
)

// signedByAll is signedStatement's envelope signed by every one of signers.
func signedByAll(t *testing.T, note []byte, named string, signers ...ed25519.PrivateKey) []byte {
	t.Helper()
	var env struct{ Payload string }
	if err := json.Unmarshal(signedStatement(t, note, named, signers[0]), &env); err != nil {
		t.Fatal(err)
	}
	payload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var sigs []map[string]string
	for _, s := range signers {
		sigs = append(sigs, map[string]string{"sig": base64.StdEncoding.EncodeToString(ed25519.Sign(s, pae(payloadType, payload)))})
	}
	out, err := json.Marshal(map[string]any{
		"payloadType": payloadType, "payload": env.Payload, "signatures": sigs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A statement that names a retired signer whose history could not be
// told is undecided, also when a pinned key's signature holds beside it:
// never accepted because of the pinned one, never refused for good.
func TestANamedRetiredSignerWithUnknownHistoryIsUndecided(t *testing.T) {
	note, q := acceptedCase(t)
	current, privCurrent := newKey(t, 2)
	old, privOld := newKey(t, 1)
	q.Keys = []string{current}
	for name, c := range map[string]struct {
		envelope []byte
		unknown  bool
		want     Verdict
	}{
		"signed by it alone, history unknown": {signedStatement(t, note, old, privOld), true,
			Verdict{Reason: ReasonRetiredSigner, Undecided: true}},
		"signed by it and a pinned key, history unknown": {signedByAll(t, note, old, privCurrent, privOld), true,
			Verdict{Reason: ReasonSigner, Undecided: true}},
		"signed by it and a pinned key, history known": {signedByAll(t, note, old, privCurrent, privOld), false,
			Verdict{Reason: ReasonSigner}},
	} {
		t.Run(name, func(t *testing.T) {
			q := q
			q.RetiredKeys = []RetiredKey{{Fingerprint: fingerprintOf(t, old), Unknown: c.unknown}}
			if got := Check(c.envelope, q); got != c.want {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}
