package proofstatement

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// statementOf decodes a note's statement, to change it and sign it again.
func statementOf(t *testing.T, note []byte) map[string]any {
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
	return st
}

// sign wraps st in a fresh envelope signed by signer, naming signer's key.
func sign(t *testing.T, st map[string]any, signer ed25519.PrivateKey) []byte {
	t.Helper()
	pub := base64.StdEncoding.EncodeToString(signer.Public().(ed25519.PublicKey))
	st["predicate"].(map[string]any)["signer"].(map[string]any)["publicKey"] = pub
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

const sourceCommit = "5555555555555555555555555555555555555555"

// reattestedCase builds a re-attested note for the accepted case's commit,
// carrying over an original note for sourceCommit. original changes the
// original's statement before origSigner signs it.
func reattestedCase(t *testing.T, origSigner, signer ed25519.PrivateKey, original func(map[string]any)) ([]byte, Question) {
	t.Helper()
	note, q := acceptedCase(t)

	orig := statementOf(t, note)
	orig["subject"].([]any)[0].(map[string]any)["digest"].(map[string]any)["gitCommit"] = sourceCommit
	if original != nil {
		original(orig)
	}
	var origEnv map[string]any
	if err := json.Unmarshal(sign(t, orig, origSigner), &origEnv); err != nil {
		t.Fatal(err)
	}

	st := statementOf(t, note)
	p := st["predicate"].(map[string]any)
	p["kind"] = "reattested"
	p["reattested"] = map[string]any{"from": sourceCommit, "original": origEnv}
	return sign(t, st, signer), q
}

// A re-attested note carries a gate's proof from the commit it ran on to a
// new commit with the same tree (the format's rules for re-attested
// notes). kiln still accepts none (ADR 0022), but it judges the original
// first, so the refusal names what is wrong: a source commit this clone
// lacks, and how to fetch it, or an original no pinned key signed.
func TestAReattestedNote(t *testing.T) {
	pinned, priv := newKey(t, 1)
	_, other := newKey(t, 9)
	withSource := func(q Question, tree string) Question {
		q.Keys = []string{pinned}
		q.Source = func(c string) (string, bool) {
			if c == sourceCommit {
				return tree, true
			}
			return "", false
		}
		return q
	}

	t.Run("its source commit is not in the clone", func(t *testing.T) {
		note, q := reattestedCase(t, priv, priv, nil)
		lacks := withSource(q, q.Tree)
		lacks.Source = func(string) (string, bool) { return "", false }
		got := Check(note, lacks)
		if got.Accepted || got.Reason != ReasonTree {
			t.Fatalf("got %+v, want a refusal for the tree", got)
		}
		for _, want := range []string{sourceCommit, "git fetch origin refs/warden/attested/" + sourceCommit} {
			if !strings.Contains(got.Detail, want) {
				t.Errorf("detail %q does not say %q", got.Detail, want)
			}
		}
	})

	t.Run("there is no repository to ask", func(t *testing.T) {
		note, q := reattestedCase(t, priv, priv, nil)
		q = withSource(q, q.Tree)
		q.Source = nil
		if got := Check(note, q); got != (Verdict{Reason: ReasonKind}) {
			t.Errorf("got %+v, want a plain refusal for the kind, as the shared vector has it", got)
		}
	})

	t.Run("its original is signed by no pinned key", func(t *testing.T) {
		note, q := reattestedCase(t, other, priv, nil)
		if got := Check(note, withSource(q, q.Tree)); got.Accepted || got.Reason != ReasonSigner {
			t.Errorf("got %+v, want a refusal for the signer", got)
		}
	})

	t.Run("its original is signed by a retired key", func(t *testing.T) {
		retired, old := newKey(t, 7)
		note, q := reattestedCase(t, old, priv, nil)
		q = withSource(q, q.Tree)
		q.RetiredKeys = []RetiredKey{{Key: retired, Covers: true}}
		if got := Check(note, q); got.Accepted || got.Reason != ReasonSigner {
			t.Errorf("got %+v, want a refusal for the signer: a retired key's cover is for the commit asked about", got)
		}
	})

	t.Run("its original is for another tree than git has for the source", func(t *testing.T) {
		note, q := reattestedCase(t, priv, priv, nil)
		if got := Check(note, withSource(q, strings.Repeat("e", 40))); got.Accepted || got.Reason != ReasonTree {
			t.Errorf("got %+v, want a refusal for the tree", got)
		}
	})

	t.Run("its source has another tree than the new commit", func(t *testing.T) {
		other := strings.Repeat("e", 40)
		note, q := reattestedCase(t, priv, priv, func(st map[string]any) {
			st["predicate"].(map[string]any)["tree"] = other
		})
		if got := Check(note, withSource(q, other)); got.Accepted || got.Reason != ReasonTree {
			t.Errorf("got %+v, want a refusal for the tree: a re-attested proof is for the same tree only", got)
		}
	})

	t.Run("its original is itself re-attested", func(t *testing.T) {
		note, q := reattestedCase(t, priv, priv, func(st map[string]any) {
			p := st["predicate"].(map[string]any)
			p["kind"] = "reattested"
			p["reattested"] = map[string]any{"from": strings.Repeat("6", 40), "original": map[string]any{}}
		})
		if got := Check(note, withSource(q, q.Tree)); got.Accepted || got.Reason != ReasonKind {
			t.Errorf("got %+v, want a refusal for the kind", got)
		}
	})

	t.Run("it carries no original", func(t *testing.T) {
		note, q := acceptedCase(t)
		st := statementOf(t, note)
		p := st["predicate"].(map[string]any)
		p["kind"] = "reattested"
		p["reattested"] = map[string]any{"from": sourceCommit}
		if got := Check(sign(t, st, priv), withSource(q, q.Tree)); got.Accepted || got.Reason != ReasonSchema {
			t.Errorf("got %+v, want a refusal for the schema", got)
		}
	})

	t.Run("everything holds", func(t *testing.T) {
		note, q := reattestedCase(t, priv, priv, nil)
		got := Check(note, withSource(q, q.Tree))
		if got.Accepted || got.Reason != ReasonKind {
			t.Fatalf("got %+v, want a refusal for the kind", got)
		}
		if !strings.Contains(got.Detail, "re-attested") {
			t.Errorf("detail %q does not say kiln accepts no re-attested note", got.Detail)
		}
	})
}
