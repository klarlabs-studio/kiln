package cli

import (
	"strings"
	"testing"
	"time"
)

// A box installed from the README used to get PATH and nothing else, so it
// signed keyless — a device-flow hang on a machine with no browser in front
// of it — and never skipped a re-prove. Every box on the first operator's
// machine had KILN_COSIGN_KEY and the GitHub App written into its plist by
// hand, which is an undocumented step by definition.
func TestBoxCarriesKilnsOperatorSettingsIntoTheUnit(t *testing.T) {
	t.Setenv("KILN_COSIGN_KEY", "k8s://signing/cosign-key")
	t.Setenv("KILN_COSIGN_SIGNING_CONFIG", "/etc/kiln/signing_config.json")
	t.Setenv("KILN_COSIGN_TRUSTED_ROOT", "/etc/kiln/trusted_root.json")
	t.Setenv("KILN_TRUSTED_KEYS", "test-warden-public-key")
	t.Setenv("KILN_RETIRED_KEYS", "SHA256:old@"+strings.Repeat("c3", 20))
	t.Setenv("KILN_GITHUB_APP_ID", "5365857")
	t.Setenv("KILN_GITHUB_APP_KEY_FILE", "/etc/kiln/app.pem")
	t.Setenv("DOCKER_HOST", "unix:///Users/me/.docker/run/docker.sock")
	t.Setenv("KILN_SIGNING_IDENTITY", "keychain:armada")
	t.Setenv("KILN_SIGNING_KEY_FINGERPRINT", "sha256:pinned")
	t.Setenv("KILN_COSIGN_PUBLIC_KEY", "/etc/kiln/cosign.pub")
	t.Setenv("KILN_GOCACHE_TOTAL_MAX_SIZE", "24GiB")
	t.Setenv("KILN_GOCACHE_MIN_FREE", "5GiB")

	a := &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln", env: carriedEnv()}
	for goos, unit := range map[string]string{"darwin": a.plist(), "linux": a.service()} {
		for _, want := range []string{
			"KILN_COSIGN_KEY", "k8s://signing/cosign-key", "KILN_SIGNING_IDENTITY", "keychain:armada",
			"KILN_SIGNING_KEY_FINGERPRINT", "sha256:pinned",
			"KILN_COSIGN_SIGNING_CONFIG", "KILN_COSIGN_TRUSTED_ROOT",
			"KILN_TRUSTED_KEYS", "KILN_GITHUB_APP_ID", "KILN_GITHUB_APP_KEY_FILE",
			"KILN_GOCACHE_TOTAL_MAX_SIZE", "24GiB", "KILN_GOCACHE_MIN_FREE", "5GiB",
			"DOCKER_HOST", "KILN_RETIRED_KEYS", "SHA256:old@" + strings.Repeat("c3", 20),
			"KILN_COSIGN_PUBLIC_KEY", "/etc/kiln/cosign.pub",
		} {
			if !strings.Contains(unit, want) {
				t.Errorf("%s unit lacks %s:\n%s", goos, want, unit)
			}
		}
	}
}

// The unit is a plain-text file in the home directory. A credential goes in
// through `kiln login` or a key file, never into the schedule.
func TestBoxNeverWritesASecretIntoTheUnit(t *testing.T) {
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "KILN_TOKEN", "KILN_WEBHOOK_SECRET"} {
		t.Setenv(k, "secret-"+k)
	}
	t.Setenv("COSIGN_PASSWORD", "hunter2")

	a := &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln", env: carriedEnv()}
	for _, unit := range []string{a.plist(), a.service()} {
		if strings.Contains(unit, "secret-") || strings.Contains(unit, "hunter2") {
			t.Errorf("a secret reached the unit:\n%s", unit)
		}
	}
}

// An unencrypted key is used with COSIGN_PASSWORD set and empty; unset, cosign
// prompts. The empty value is not a secret and has to survive the install.
func TestBoxKeepsAnEmptyCosignPassword(t *testing.T) {
	t.Setenv("KILN_COSIGN_KEY", "/etc/kiln/cosign.key")
	t.Setenv("COSIGN_PASSWORD", "")

	env := carriedEnv()
	if v, ok := env["COSIGN_PASSWORD"]; !ok || v != "" {
		t.Errorf("COSIGN_PASSWORD = %q, %v; want carried and empty", v, ok)
	}
}

// KILN_DRY in the installing shell is a rehearsal flag. A schedule that
// inherited it would plan forever and publish nothing, silently.
func TestBoxDoesNotCarryADryRun(t *testing.T) {
	t.Setenv("KILN_DRY", "1")
	if _, ok := carriedEnv()["KILN_DRY"]; ok {
		t.Error("KILN_DRY carried into the schedule")
	}
}

func TestPlistValuesAreEscaped(t *testing.T) {
	a := &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln",
		env: map[string]string{"KILN_COSIGN_KEY": "hashivault://a&b<c>"}}
	if !strings.Contains(a.plist(), "hashivault://a&amp;b&lt;c&gt;") {
		t.Errorf("value not escaped:\n%s", a.plist())
	}
}

// A box's tick tells the build queue when it is back, so the box that just
// built waits for this one's deferred job until then (#217). The interval is
// the box's own --every, whatever the installing shell says.
func TestBoxTellsItsTickHowOftenItRuns(t *testing.T) {
	t.Setenv("KILN_TICK_EVERY", "1h")
	a, err := newAgent("/srv/app", 30*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	for goos, unit := range map[string]string{"darwin": a.plist(), "linux": a.service()} {
		if !strings.Contains(unit, "KILN_TICK_EVERY") || !strings.Contains(unit, "30m0s") {
			t.Errorf("%s unit does not say the tick runs every 30m:\n%s", goos, unit)
		}
		if strings.Contains(unit, "1h") {
			t.Errorf("%s unit carried the shell's KILN_TICK_EVERY:\n%s", goos, unit)
		}
	}
}

// An age identity pasted into a carried variable in place of its reference
// would be written into the plain-text unit (review S-4). Install leaves the
// variable out rather than write it, whatever variable carries it.
func TestBoxNeverWritesAnAgeIdentityIntoTheUnit(t *testing.T) {
	secret := "AGE-SECRET-" + "KEY-1" + strings.Repeat("Q", 58)
	t.Setenv("KILN_SIGNING_IDENTITY", "keychain:"+secret)
	t.Setenv("KILN_COSIGN_KEY", "sops://"+strings.ToLower(secret))
	t.Setenv("KILN_TRUSTED_KEYS", "test-warden-public-key")

	a := &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln", env: carriedEnv()}
	for _, unit := range []string{a.plist(), a.service()} {
		if strings.Contains(strings.ToUpper(unit), "QQQQ") {
			t.Errorf("an age identity reached the unit:\n%s", unit)
		}
		if !strings.Contains(unit, "test-warden-public-key") {
			t.Errorf("the other carried settings were dropped too:\n%s", unit)
		}
	}
	if got := withheldIdentity(); len(got) != 2 {
		t.Errorf("withheldIdentity = %v, want both variables named", got)
	}
}

// Install refuses a relative KILN_GITGUARD_DIR rather than write it into the
// unit: the box would keep its records under its clone, or refuse to boot
// (#266).
func TestBoxRefusesARelativeGitGuardDir(t *testing.T) {
	t.Setenv("KILN_GITGUARD_DIR", "gitguard")
	if _, err := newAgent("/srv/app", 30*time.Minute, false); err == nil || !strings.Contains(err.Error(), "KILN_GITGUARD_DIR") {
		t.Errorf("newAgent = %v, want KILN_GITGUARD_DIR refused", err)
	}
	t.Setenv("KILN_GITGUARD_DIR", "/var/kiln/gitguard")
	if _, err := newAgent("/srv/app", 30*time.Minute, false); err != nil {
		t.Errorf("newAgent with an absolute KILN_GITGUARD_DIR: %v", err)
	}
}

// The sweep without a record ends what it finds only when the box's unit
// says so: an install from a shell that sets it writes it into the unit.
func TestBoxCarriesTheSweepModeIntoTheUnit(t *testing.T) {
	t.Setenv("KILN_SWEEP_UNRECORDED", "end")
	if got := carriedEnv()["KILN_SWEEP_UNRECORDED"]; got != "end" {
		t.Errorf("KILN_SWEEP_UNRECORDED = %q, want end carried into the unit", got)
	}
}
