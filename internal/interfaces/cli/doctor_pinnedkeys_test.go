package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

// ownKey is the fingerprint warden signs this box's gate with in these tests.
const ownKey = "139e6eb9e2611c76"

// pinnedLine is doctor's line about one pinned key, by its fingerprint.
func pinnedLine(out, fp string) string {
	for l := range strings.SplitSeq(out, "\n") {
		if strings.Contains(l, "KILN_TRUSTED_KEYS") && strings.Contains(l, fp) {
			return l
		}
	}
	return ""
}

// After the move, doctor run as the box user says which pinned key is the
// box's own, the one its gate signs with, and which are others: a key
// pinned while a tool directory could still be replaced stays visible. It
// names public fingerprints only, a full public key as its fingerprint.
func TestDoctorSaysWhichPinnedKeyIsTheBoxsOwn(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	full := base64.StdEncoding.EncodeToString(pub)
	sum := sha256.Sum256(pub)
	otherFP := hex.EncodeToString(sum[:8])

	repoWith(t, "")
	t.Setenv("KILN_WARDEN", signingWarden(t, ownKey))
	t.Setenv("KILN_TRUSTED_KEYS", ownKey+","+full+",SHA256:anSSHKey")
	out, _, _ := capture(t, "doctor")

	if l := pinnedLine(out, ownKey); !strings.Contains(l, "this box's own warden key") || strings.Contains(l, "another") ||
		!strings.HasPrefix(strings.TrimSpace(l), "ok") {
		t.Errorf("no line naming %s as the box's own key:\n%s", ownKey, out)
	}
	for _, fp := range []string{otherFP, "SHA256:anSSHKey"} {
		if l := pinnedLine(out, fp); !strings.Contains(l, "another") {
			t.Errorf("no line naming %s as another's key:\n%s", fp, out)
		}
	}
	if strings.Contains(out, full) {
		t.Errorf("doctor printed a full public key, not its fingerprint:\n%s", out)
	}
}

// A box whose own key is not pinned re-proves what it proved itself: doctor
// warns, naming the key. A warning, never a refusal.
func TestDoctorWarnsWhenTheBoxsOwnKeyIsNotPinned(t *testing.T) {
	repoWith(t, "")
	t.Setenv("KILN_WARDEN", signingWarden(t, ownKey))
	t.Setenv("KILN_TRUSTED_KEYS", "fedcba9876543210")
	out, _, _ := capture(t, "doctor")
	var warned bool
	for l := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "warn") && strings.Contains(l, ownKey) && strings.Contains(l, "KILN_TRUSTED_KEYS") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no warning that the box's own key %s is not pinned:\n%s", ownKey, out)
	}
	if l := pinnedLine(out, "fedcba9876543210"); !strings.Contains(l, "another") {
		t.Errorf("the pinned key is not named as another's:\n%s", out)
	}
}

// Where warden cannot say which key it signs with, doctor says it cannot
// tell, and claims nothing about the pinned keys.
func TestDoctorClaimsNothingAboutPinnedKeysWithoutWarden(t *testing.T) {
	repoWith(t, "")
	t.Setenv("KILN_WARDEN", signingWarden(t, ""))
	t.Setenv("KILN_TRUSTED_KEYS", ownKey)
	out, _, _ := capture(t, "doctor")
	if l := pinnedLine(out, ownKey); strings.Contains(l, "this box's own warden key") || strings.Contains(l, "another") {
		t.Errorf("claimed which key is the box's own without warden: %s", l)
	}
	if !strings.Contains(out, "which pinned key") {
		t.Errorf("doctor does not say it cannot tell which pinned key is the box's own:\n%s", out)
	}
}
