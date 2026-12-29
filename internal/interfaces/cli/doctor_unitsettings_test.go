package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
)

const unitRemote = "https://github.com/example/app"

// unitBox is a checkout with an installed unit carrying env, run by doctor
// from a shell that sets none of it (#383).
func unitBox(t *testing.T, env map[string]string) *gittest.Repo {
	t.Helper()
	repo := repoWith(t, "")
	operatorHome(t)
	for _, k := range []string{"KILN_REMOTE_URL", "KILN_REMOTE_URLS", "GITHUB_REPOSITORY", "KILN_TRUSTED_KEYS", "KILN_RETIRED_KEYS", "KILN_CONFINE"} {
		t.Setenv(k, "")
	}
	if env == nil {
		return repo
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	installedUnitFor(t, dir, env)
	return repo
}

func remoteLine(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "remote origin") {
			return l
		}
	}
	return ""
}

// #383: doctor reads the URL the box's unit pins, not this shell's, and
// says where it read it.
func TestDoctorReadsTheRemoteURLFromTheBoxsUnit(t *testing.T) {
	unitBox(t, map[string]string{"KILN_REMOTE_URL": unitRemote})
	out, _, _ := capture(t, "doctor")
	l := remoteLine(out)
	if strings.Contains(l, "no URL pinned") || !strings.Contains(l, unitRemote) || !strings.Contains(l, "the box's unit") {
		t.Errorf("doctor did not read the unit's KILN_REMOTE_URL, or did not say so: %q\n%s", l, out)
	}
}

// Without a unit, this shell's URL is used and named as this shell's.
func TestDoctorSaysWhenTheRemoteURLIsThisShells(t *testing.T) {
	unitBox(t, nil)
	t.Setenv("KILN_REMOTE_URL", unitRemote)
	out, _, _ := capture(t, "doctor")
	if l := remoteLine(out); !strings.Contains(l, unitRemote) || !strings.Contains(l, "this shell") {
		t.Errorf("doctor did not name this shell as the URL's source: %q\n%s", l, out)
	}
}

// Neither the unit nor this shell pins one: the warning stays.
func TestDoctorWarnsWhenNeitherTheUnitNorTheShellPinsAURL(t *testing.T) {
	unitBox(t, map[string]string{"KILN_TRUSTED_KEYS": ownKey})
	out, _, _ := capture(t, "doctor")
	if l := remoteLine(out); !strings.Contains(l, "no URL pinned") {
		t.Errorf("doctor did not warn about an unpinned remote: %q\n%s", l, out)
	}
}

// The unit's URL wins over this shell's: doctor checks what the box runs.
func TestTheUnitsRemoteURLWinsOverThisShells(t *testing.T) {
	unitBox(t, map[string]string{"KILN_REMOTE_URL": unitRemote})
	t.Setenv("KILN_REMOTE_URL", "https://github.com/someone/else")
	out, _, _ := capture(t, "doctor")
	if l := remoteLine(out); !strings.Contains(l, unitRemote) || strings.Contains(l, "someone/else") {
		t.Errorf("doctor read this shell's URL over the unit's: %q\n%s", l, out)
	}
}

// Every setting a check reads comes from the same place: a unit pinning
// trusted and retired keys is not reported as retired keys without trusted
// ones because this shell sets only KILN_RETIRED_KEYS.
func TestDoctorReadsTheRetiredKeysFromTheSameUnitAsTheTrustedOnes(t *testing.T) {
	unitBox(t, map[string]string{"KILN_TRUSTED_KEYS": ownKey, "KILN_RETIRED_KEYS": "SHA256:unitold@" + strings.Repeat("c3", 20)})
	t.Setenv("KILN_RETIRED_KEYS", "SHA256:shellold@"+strings.Repeat("d4", 20))
	out, _, _ := capture(t, "doctor")
	if out == "" || strings.Contains(out, "KILN_RETIRED_KEYS is set without KILN_TRUSTED_KEYS") {
		t.Errorf("doctor mixed the unit's trusted keys with this shell's retired ones:\n%s", out)
	}
}

// KILN_CONFINE is the unit's too: a bad value in this shell is not the box's.
func TestDoctorReadsKilnConfineFromTheBoxsUnit(t *testing.T) {
	unitBox(t, map[string]string{"KILN_CONFINE": "auto"})
	t.Setenv("KILN_CONFINE", "sometimes")
	out, _, _ := capture(t, "doctor")
	if strings.Contains(out, "sometimes") {
		t.Errorf("doctor judged this shell's KILN_CONFINE, not the unit's:\n%s", out)
	}
}

// A single variable is the unit's too: an age identity the box's unit
// hands every build step is flagged though this shell has none.
func TestDoctorFlagsAnAgeIdentityInTheBoxsUnit(t *testing.T) {
	repoWith(t, publishingPipeline)
	operatorHome(t)
	for _, k := range []string{"SOPS_AGE_KEY", "SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY_CMD", "KUBECONFIG", "KILN_COSIGN_KEY"} {
		t.Setenv(k, "")
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	installedUnitFor(t, dir, map[string]string{"SOPS_AGE_KEY_FILE": "/etc/kiln/age.txt"})
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "SOPS_AGE_KEY_FILE is set") {
		t.Errorf("doctor did not flag the unit's age identity:\n%s", out)
	}
}

// The gate's signer is asked of the box's warden, as the pinned-keys check
// asks it: a box whose warden signs with an SSH key, and whose unit does not
// sign source summaries with it, is warned about though this shell's warden
// signs with another key.
func TestDoctorAsksTheBoxsWardenWhichKeyTheGateSignsWith(t *testing.T) {
	unitBox(t, nil)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	sshKey := "SHA256:" + strings.Repeat("A", 43)
	installedUnitFor(t, dir, map[string]string{"KILN_WARDEN": filepath.Join(wardenDir(t, sshKey), "warden")})
	t.Setenv("KILN_WARDEN", signingWarden(t, ownKey))
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "the gate signs with the SSH key "+sshKey) {
		t.Errorf("doctor did not ask the box's warden for the gate's key:\n%s", out)
	}
}

// A unit naming warden by an absolute path is checked like one found on
// PATH: a missing file, or one that is not an executable regular file, is
// reported as not found, never as installed.
func TestDoctorChecksAnAbsoluteToolPathInTheBoxsUnit(t *testing.T) {
	notExec := filepath.Join(t.TempDir(), "warden")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing":        filepath.Join(t.TempDir(), "gone", "warden"),
		"not executable": notExec,
		"a directory":    t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			unitBox(t, map[string]string{"KILN_WARDEN": path})
			out, _, _ := capture(t, "doctor")
			if strings.Contains(out, path+" at ") || !strings.Contains(out, path+" not found: kiln cannot pass a commit") {
				t.Errorf("doctor did not refuse the unit's warden %s:\n%s", path, out)
			}
		})
	}
}

// #374's release proof is read from the box's unit too: a public key only
// the unit carries proves the box's releases.
func TestDoctorReadsTheReleaseProofKeyFromTheBoxsUnit(t *testing.T) {
	pub := filepath.Join(t.TempDir(), "cosign.pub")
	if err := os.WriteFile(pub, []byte("-----BEGIN PUBLIC KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoWith(t, publishingPipeline)
	operatorHome(t)
	for _, k := range []string{"KILN_COSIGN_KEY", "KILN_COSIGN_PUBLIC_KEY"} {
		t.Setenv(k, "")
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	installedUnitFor(t, dir, map[string]string{"KILN_COSIGN_KEY": "k8s://signing/cosign-key", "KILN_COSIGN_PUBLIC_KEY": pub})
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "a tag's release is proven with KILN_COSIGN_PUBLIC_KEY="+pub) {
		t.Errorf("doctor did not read the release proof key from the unit:\n%s", out)
	}
}
