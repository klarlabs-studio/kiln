package cli

import (
	"os"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/gittest"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// installed is a box's unit as a reinstall finds it.
func installed() installedUnit {
	return installedUnit{
		exe: "/opt/homebrew/bin/kiln", command: "watch", workdir: "/srv/app", every: 15 * time.Minute,
		path: "/opt/homebrew/bin:/usr/bin:/bin",
		env: map[string]string{
			"PATH":                "/opt/homebrew/bin:/usr/bin:/bin",
			"KILN_COSIGN_KEY":     "k8s://signing/cosign-key",
			"KILN_TRUSTED_KEYS":   "key-a",
			"KILN_MAX_PARALLEL":   "2",
			"KILN_GITHUB_APP_ID":  "5365857",
			"KILN_TICK_EVERY":     "15m0s",
			"KUBECONFIG":          os.DevNull,
			"KILN_REMOTE_URL":     "https://github.com/example/app.git",
			"KILN_DOCKER_ENGINE":  "unix:///var/run/docker.sock",
			"KILN_KEYCHAIN_EXTRA": "box-secrets",
		},
	}
}

// reinstalling is a fresh agent for the box, as newAgent builds it from a
// shell that sets nothing kiln carries.
func reinstalling(t *testing.T) *agent {
	t.Helper()
	for _, k := range carried {
		t.Setenv(k, "")
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	a, err := newAgent("/srv/app", 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	a.exe = "/opt/homebrew/bin/kiln"
	return a
}

func notesSay(t *testing.T, notes []string, want string) {
	t.Helper()
	for _, n := range notes {
		if strings.Contains(n, want) {
			return
		}
	}
	t.Errorf("no note says %q:\n%s", want, strings.Join(notes, "\n"))
}

// A plain reinstall starts from the installed unit (#381): a setting the
// installing shell does not set is kept, the interval and the branches-only
// mode stay as installed, and PATH stays the unit's, with a note when the
// shell's differs.
func TestAReinstallKeepsTheInstalledUnitsSettings(t *testing.T) {
	a := reinstalling(t)
	in := installed()
	in.command = "poll"
	notes, err := a.keepInstalled(in, installFlags{})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"KILN_COSIGN_KEY", "KILN_TRUSTED_KEYS", "KILN_MAX_PARALLEL", "KILN_GITHUB_APP_ID"} {
		if a.env[k] != in.env[k] {
			t.Errorf("%s = %q, want the unit's %q", k, a.env[k], in.env[k])
		}
	}
	if a.every != 15*time.Minute || a.env["KILN_TICK_EVERY"] != "15m0s" {
		t.Errorf("every = %s, tick %q; want the unit's 15m", a.every, a.env["KILN_TICK_EVERY"])
	}
	if !a.branchesOnly {
		t.Error("the branches-only box became a full watch")
	}
	if a.path() != in.path {
		t.Errorf("PATH = %q, want the unit's %q", a.path(), in.path)
	}
	notesSay(t, notes, "PATH")
}

// A value the shell sets, or a flag, replaces the unit's, named.
func TestAReinstallNamesWhatTheShellAndFlagsReplace(t *testing.T) {
	a := reinstalling(t)
	t.Setenv("KILN_MAX_PARALLEL", "4")
	a.env["KILN_MAX_PARALLEL"] = "4"
	every, branches := 10*time.Minute, true
	notes, err := a.keepInstalled(installed(), installFlags{every: &every, branchesOnly: &branches})
	if err != nil {
		t.Fatal(err)
	}
	if a.env["KILN_MAX_PARALLEL"] != "4" || a.every != every || !a.branchesOnly {
		t.Errorf("max parallel %q, every %s, branches-only %t; want the shell's and the flags'", a.env["KILN_MAX_PARALLEL"], a.every, a.branchesOnly)
	}
	notesSay(t, notes, "KILN_MAX_PARALLEL")
	notesSay(t, notes, "--every 10m0s replaces the installed 15m0s")
	notesSay(t, notes, "--branches-only")
}

// A variable install does not know is kept, named.
func TestAReinstallKeepsAVariableItDoesNotKnow(t *testing.T) {
	a := reinstalling(t)
	notes, err := a.keepInstalled(installed(), installFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if a.env["KILN_KEYCHAIN_EXTRA"] != "box-secrets" {
		t.Errorf("KILN_KEYCHAIN_EXTRA = %q, want it kept", a.env["KILN_KEYCHAIN_EXTRA"])
	}
	notesSay(t, notes, "KILN_KEYCHAIN_EXTRA")
}

// A program other than kiln (a wrapper that sets up the box's environment)
// is kept; a kiln binary is replaced by the one installing.
func TestAReinstallKeepsAWrapperProgram(t *testing.T) {
	a := reinstalling(t)
	in := installed()
	in.exe = "/usr/local/bin/kiln-box"
	notes, err := a.keepInstalled(in, installFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if a.exe != "/usr/local/bin/kiln-box" {
		t.Errorf("exe = %q, want the wrapper kept", a.exe)
	}
	notesSay(t, notes, "/usr/local/bin/kiln-box")

	b := reinstalling(t)
	old := installed()
	old.exe = "/opt/homebrew/Caskroom/kiln/0.14.2/kiln"
	if _, err := b.keepInstalled(old, installFlags{}); err != nil {
		t.Fatal(err)
	}
	if b.exe != "/opt/homebrew/bin/kiln" {
		t.Errorf("exe = %q, want this kiln", b.exe)
	}
}

// The unit's kubeconfig opt-in is kept. A KUBECONFIG without one is not
// turned into one: its runs get the null device (ADR 0013), and the note
// names it, the command that keeps it, and why ~/.kube is refused.
func TestAReinstallAndTheClusterFile(t *testing.T) {
	a := reinstalling(t)
	in := installed()
	in.env[execx.KubeconfigOptIn] = "/etc/kiln/signer.kubeconfig"
	in.env["KUBECONFIG"] = "/etc/kiln/signer.kubeconfig"
	if _, err := a.keepInstalled(in, installFlags{}); err != nil {
		t.Fatal(err)
	}
	if a.env[execx.KubeconfigOptIn] != "/etc/kiln/signer.kubeconfig" || a.env["KUBECONFIG"] != "/etc/kiln/signer.kubeconfig" {
		t.Errorf("opt-in %q, KUBECONFIG %q; want the unit's file kept", a.env[execx.KubeconfigOptIn], a.env["KUBECONFIG"])
	}

	b := reinstalling(t)
	hand := installed()
	hand.env["KUBECONFIG"] = "/Users/op/.kube/ci.yaml"
	notes, err := b.keepInstalled(hand, installFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if b.env["KUBECONFIG"] != os.DevNull || b.env[execx.KubeconfigOptIn] != "" {
		t.Errorf("KUBECONFIG %q, opt-in %q; want the null device and no opt-in", b.env["KUBECONFIG"], b.env[execx.KubeconfigOptIn])
	}
	notesSay(t, notes, "KUBECONFIG=/Users/op/.kube/ci.yaml")
	notesSay(t, notes, "--kubeconfig FILE")
	notesSay(t, notes, "~/.kube")
}

// kiln box install over an installed box, from a shell that sets none of
// its settings, writes them back and says so (#381).
func TestBoxInstallOverAnInstalledBoxKeepsItsUnit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	recordingStubs(t)
	stubDocker(t, newColima, nil)
	askedEngines(t, nil)
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")

	old := reinstallingAt(t, repo.Dir)
	old.exe = "/usr/local/bin/kiln-box"
	old.every = 15 * time.Minute
	old.env["KILN_COSIGN_KEY"] = "k8s://signing/cosign-key"
	old.env["KILN_KEYCHAIN_EXTRA"] = "box-secrets"
	old.env["DOCKER_HOST"] = newColima
	if strings.HasSuffix(old.unit, ".plist") {
		writeUnit(t, old.unit, old.plist())
	} else {
		writeUnit(t, old.servicePath(), old.service())
		writeUnit(t, old.unit, old.timer())
	}
	for _, k := range carried {
		t.Setenv(k, "")
	}

	out, errOut, code := capture(t, "box", "install", "--dir", repo.Dir)
	if code != 0 {
		t.Fatalf("install exited %d\n%s%s", code, out, errOut)
	}
	unit := old.unit
	if !strings.HasSuffix(unit, ".plist") {
		unit = old.servicePath()
	}
	raw, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"k8s://signing/cosign-key", "KILN_KEYCHAIN_EXTRA", "/usr/local/bin/kiln-box"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the new unit lacks %q:\n%s", want, raw)
		}
	}
	if !strings.Contains(out+errOut, "KILN_KEYCHAIN_EXTRA is kept") || !strings.Contains(out+errOut, "every 15m0s") {
		t.Errorf("install does not say what it kept:\n%s%s", out, errOut)
	}
}

// reinstallingAt is reinstalling for a real checkout.
func reinstallingAt(t *testing.T, dir string) *agent {
	t.Helper()
	a, err := newAgent(dir, 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	return a
}
