package sopsage

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
)

// kiln encrypts only to post-quantum recipients (#272): a file encrypted to
// a classic X25519 recipient can be harvested now and opened once X25519
// falls. A classic one is refused, naming how to make a post-quantum one.
func TestEncryptRefusesAClassicRecipient(t *testing.T) {
	classic := recipientOf(t, identities(t, "test-only-identity-x25519.txt")[0])
	pq := recipientOf(t, identities(t, "test-only-identity-pq.txt")[0])
	for name, rs := range map[string][]string{
		"classic alone":   {classic},
		"classic with pq": {pq, classic},
	} {
		t.Run(name, func(t *testing.T) {
			doc, err := Encrypt([]byte("plain"), rs, time.Now())
			if err == nil {
				t.Fatalf("encrypted to a classic recipient: %s", doc)
			}
			if !strings.Contains(err.Error(), "post-quantum") || !strings.Contains(err.Error(), "kiln signing identity") {
				t.Errorf("the refusal does not say what to use instead: %v", err)
			}
			// It names the recipient as classic, not as malformed: the
			// operator gave a valid recipient of the wrong kind.
			if !strings.Contains(err.Error(), "is a classic X25519 recipient") {
				t.Errorf("the refusal does not say the recipient is classic: %v", err)
			}
		})
	}
	doc, err := Encrypt([]byte("plain"), []string{pq}, time.Now())
	if err != nil {
		t.Fatalf("a post-quantum recipient: %v", err)
	}
	got, err := Decrypt(doc, identities(t, "test-only-identity-pq.txt")...)
	if err != nil || string(got) != "plain" {
		t.Fatalf("round trip: %q, %v", got, err)
	}
}

// Reading still accepts both: a file sops wrote to a classic recipient
// opens, and its classic recipients are named so the caller can warn.
func TestClassicRecipientsAreNamed(t *testing.T) {
	classic := recipientOf(t, identities(t, "test-only-identity-x25519.txt")[0])
	pq := recipientOf(t, identities(t, "test-only-identity-pq.txt")[0])
	got, err := ClassicRecipients(fixture(t, "sops-x25519.json"))
	if err != nil || !slices.Equal(got, []string{classic}) {
		t.Errorf("sops-x25519.json: %q, %v; want its classic recipient", got, err)
	}
	if got, err := ClassicRecipients(fixture(t, "sops-pq.json")); err != nil || len(got) != 0 {
		t.Errorf("sops-pq.json: %q, %v; want none", got, err)
	}
	// One file with both: the data key is wrapped to the classic one too,
	// so it is as harvestable as a classic-only file.
	var x, p map[string]any
	if err := json.Unmarshal(fixture(t, "sops-x25519.json"), &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(fixture(t, "sops-pq.json"), &p); err != nil {
		t.Fatal(err)
	}
	stanzas := append(p["sops"].(map[string]any)["age"].([]any), x["sops"].(map[string]any)["age"].([]any)...)
	p["sops"].(map[string]any)["age"] = stanzas
	mixed, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ClassicRecipients(mixed); err != nil || !slices.Equal(got, []string{classic}) {
		t.Errorf("a mixed file: %q, %v; want the classic recipient alone, not %s", got, err, pq)
	}
	if _, err := ClassicRecipients([]byte("not a document")); err == nil {
		t.Error("a malformed document: no error")
	}
}

func TestPostQuantumTellsTheKindsApart(t *testing.T) {
	hybrid, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	for r, want := range map[string]bool{
		hybrid.Recipient().String():                                       true,
		recipientOf(t, identities(t, "test-only-identity-x25519.txt")[0]): false,
		"":                     false,
		"age1pq1notarecipient": false,
	} {
		if got := PostQuantum(r); got != want {
			t.Errorf("PostQuantum(%.20s…) = %v, want %v", r, got, want)
		}
	}
}
