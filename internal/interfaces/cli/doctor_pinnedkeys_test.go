package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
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
	sshFP := "SHA256:" + strings.Repeat("A", 43)
	t.Setenv("KILN_TRUSTED_KEYS", ownKey+","+full+","+sshFP)
	out, _, _ := capture(t, "doctor")

	if l := pinnedLine(out, ownKey); !strings.Contains(l, "this box's own warden key") || strings.Contains(l, "another") ||
		!strings.HasPrefix(strings.TrimSpace(l), "ok") {
		t.Errorf("no line naming %s as the box's own key:\n%s", ownKey, out)
	}
	for _, fp := range []string{otherFP, sshFP} {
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

// installedUnitFor writes a box's installed unit, run by its own user, for
// the checkout dir, with env in it, where doctor looks for system units.
func installedUnitFor(t *testing.T, dir string, env map[string]string) {
	t.Helper()
	system := t.TempDir()
	prev := boxSystemUnitDirs
	boxSystemUnitDirs = []string{system}
	t.Cleanup(func() { boxSystemUnitDirs = prev })
	vars := ""
	for k, v := range env {
		vars += "<key>" + k + "</key><string>" + v + "</string>"
	}
	plist := `<plist version="1.0"><dict><key>Label</key><string>x</string><key>UserName</key><string>_kiln-app</string>` +
		`<key>ProgramArguments</key><array><string>/usr/local/bin/kiln</string><string>watch</string></array>` +
		`<key>WorkingDirectory</key><string>` + dir + `</string>` +
		`<key>EnvironmentVariables</key><dict><key>PATH</key><string>/usr/bin</string>` + vars + `</dict></dict></plist>`
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"app.plist"), plist)
}

// vee kiln-m3-b, 4: after the move the keys live in the box's unit, not in
// the shell of whoever runs doctor as the box user. Doctor reads them from
// the installed unit for this checkout.
func TestDoctorReadsThePinnedKeysFromTheBoxsUnit(t *testing.T) {
	repoWith(t, "")
	operatorHome(t)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	installedUnitFor(t, dir, map[string]string{"KILN_TRUSTED_KEYS": ownKey + ",fedcba9876543210"})
	t.Setenv("KILN_WARDEN", signingWarden(t, ownKey))
	out, _, _ := capture(t, "doctor")
	if l := pinnedLine(out, ownKey); !strings.Contains(l, "this box's own warden key") {
		t.Errorf("doctor did not check the unit's keys:\n%s", out)
	}
	if l := pinnedLine(out, "fedcba9876543210"); !strings.Contains(l, "another") {
		t.Errorf("doctor did not name the unit's other key:\n%s", out)
	}
}

// With no unit it can read and no KILN_TRUSTED_KEYS in this shell, doctor
// says that nothing was checked.
func TestDoctorSaysWhenItCheckedNoPinnedKeys(t *testing.T) {
	repoWith(t, "")
	operatorHome(t)
	t.Setenv("KILN_WARDEN", signingWarden(t, ownKey))
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "pinned warden keys not checked") {
		t.Errorf("doctor does not say it checked no pinned keys:\n%s", out)
	}
}

// Keys from this shell are said to be this shell's, not the box's.
func TestDoctorSaysWhenThePinnedKeysAreThisShells(t *testing.T) {
	repoWith(t, "")
	operatorHome(t)
	t.Setenv("KILN_WARDEN", signingWarden(t, ownKey))
	t.Setenv("KILN_TRUSTED_KEYS", ownKey)
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "this shell's KILN_TRUSTED_KEYS") {
		t.Errorf("doctor does not say the keys are this shell's:\n%s", out)
	}
}

// What warden names as its key is printed only in a fingerprint form.
func TestDoctorPrintsWardensKeyOnlyAsAFingerprint(t *testing.T) {
	for name, named := range map[string]string{
		"no key at all":             "not a key; \x1b[31mred",
		"an SSH form, one bad byte": "SHA256:" + strings.Repeat("A", 38) + "\x1b[31m",
	} {
		t.Run(name, func(t *testing.T) {
			repoWith(t, "")
			operatorHome(t)
			t.Setenv("KILN_WARDEN", signingWarden(t, named))
			t.Setenv("KILN_TRUSTED_KEYS", "fedcba9876543210")
			out, _, _ := capture(t, "doctor")
			if strings.Contains(out, "not a key") || strings.Contains(out, "\x1b[31m") {
				t.Errorf("doctor printed what warden named, which is no fingerprint:\n%s", out)
			}
			if l := pinnedLine(out, "fedcba9876543210"); strings.Contains(l, "another") || strings.Contains(l, "own") {
				t.Errorf("doctor judged the pinned key against no fingerprint: %s", l)
			}
		})
	}
}
