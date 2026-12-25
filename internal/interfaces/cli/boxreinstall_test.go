package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"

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
	t.Setenv("HOME", t.TempDir())
	signer := filepath.Join(t.TempDir(), "signer.kubeconfig")
	writeUnit(t, signer, "apiVersion: v1\nkind: Config\n")
	a := reinstalling(t)
	in := installed()
	in.env[execx.KubeconfigOptIn] = signer
	in.env["KUBECONFIG"] = signer
	if _, err := a.keepInstalled(in, installFlags{}); err != nil {
		t.Fatal(err)
	}
	if a.env[execx.KubeconfigOptIn] != signer || a.env["KUBECONFIG"] != signer {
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

// (1) The unit's docker engine stays unless the installing shell sets
// DOCKER_HOST; a reinstall from a shell on another context does not move
// the box. When the shell's DOCKER_HOST changes it, both are named.
func TestAReinstallKeepsTheUnitsDockerEngine(t *testing.T) {
	const other = "unix:///Users/me/.docker/run/docker.sock"
	for _, shell := range []string{"", other} {
		t.Run("shell="+shell, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			recordingStubs(t)
			stubDocker(t, other, nil)
			askedEngines(t, nil)
			repo := gittest.New(t)
			repo.Commit("first", "a.txt", "a\n")
			old := reinstallingAt(t, repo.Dir)
			old.env["DOCKER_HOST"], old.env[containerguard.RecordVar] = newColima, newColima
			writeInstalled(t, old)
			for _, k := range carried {
				t.Setenv(k, "")
			}
			t.Setenv("DOCKER_HOST", shell)

			out, errOut, code := capture(t, "box", "install", "--dir", repo.Dir)
			if code != 0 {
				t.Fatalf("install exited %d\n%s%s", code, out, errOut)
			}
			env, err := unitEnvironment(installedPath(old))
			if err != nil {
				t.Fatal(err)
			}
			want := newColima
			if shell != "" {
				want = shell
				if !strings.Contains(out+errOut, newColima) || !strings.Contains(out+errOut, other) {
					t.Errorf("the engine changed without naming both:\n%s%s", out, errOut)
				}
			}
			if env[containerguard.RecordVar] != want || env["DOCKER_HOST"] != want {
				t.Errorf("engine %q, DOCKER_HOST %q; want %q", env[containerguard.RecordVar], env["DOCKER_HOST"], want)
			}
		})
	}
}

// (2) The unit's kubeconfig opt-in passes the check --kubeconfig makes; one
// that fails it refuses the install, with the reason.
func TestAReinstallChecksTheUnitsKubeconfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	inKube := filepath.Join(home, ".kube", "ci.yaml")
	writeUnit(t, inKube, "apiVersion: v1\n")
	for name, f := range map[string]string{"missing": filepath.Join(t.TempDir(), "gone.yaml"), "in ~/.kube": inKube} {
		t.Run(name, func(t *testing.T) {
			a := reinstalling(t)
			in := installed()
			in.env[execx.KubeconfigOptIn], in.env["KUBECONFIG"] = f, f
			if _, err := a.keepInstalled(in, installFlags{}); err == nil || !strings.Contains(err.Error(), execx.KubeconfigOptIn) {
				t.Errorf("err = %v, want the unit's %s refused", err, execx.KubeconfigOptIn)
			}
		})
	}
}

// (3) A remote URL with a credential in the unit refuses the install, as
// boot refuses it; and the remote is printed redacted either way.
func TestAReinstallRefusesARemoteURLWithACredential(t *testing.T) {
	a := reinstalling(t)
	in := installed()
	in.env["KILN_REMOTE_URL"] = "https://tok:secret@github.com/example/app.git"
	_, err := a.keepInstalled(in, installFlags{})
	if err == nil || !strings.Contains(err.Error(), "credential") || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v, want the credential refused, unprinted", err)
	}

	b := reinstalling(t)
	b.env["KILN_REMOTE_URL"] = "https://tok:secret@github.com/example/app.git"
	var buf strings.Builder
	b.recordRemoteURL(t.Context(), IO{Out: &buf, Err: &buf})
	if strings.Contains(buf.String(), "secret") {
		t.Errorf("the remote is printed with its credential: %s", buf.String())
	}
}

// (4) A secret in the unit is not copied into the new one: a non-empty
// COSIGN_PASSWORD, a value holding an age identity. Each is named, never
// its value. A Linux unit that reads an EnvironmentFile is refused, named.
func TestAReinstallDoesNotCarrySecrets(t *testing.T) {
	a := reinstalling(t)
	in := installed()
	in.env["COSIGN_PASSWORD"] = "hunter2"
	in.env["KILN_SIGNING_IDENTITY"] = "AGE-SECRET-KEY-1QQQQ"
	notes, err := a.keepInstalled(in, installFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if a.env["COSIGN_PASSWORD"] != "" || a.env["KILN_SIGNING_IDENTITY"] != "" {
		t.Errorf("COSIGN_PASSWORD %q, KILN_SIGNING_IDENTITY %q: a secret was copied", a.env["COSIGN_PASSWORD"], a.env["KILN_SIGNING_IDENTITY"])
	}
	notesSay(t, notes, "COSIGN_PASSWORD")
	notesSay(t, notes, "KILN_SIGNING_IDENTITY")
	for _, n := range notes {
		if strings.Contains(n, "hunter2") || strings.Contains(n, "QQQQ") {
			t.Errorf("a note prints a secret: %s", n)
		}
	}

	t.Setenv("HOME", t.TempDir())
	l := reinstalling(t)
	l.goos, l.unit = "linux", filepath.Join(t.TempDir(), "de.klarlabs.kiln.app.timer")
	writeUnit(t, l.servicePath(), "[Service]\nExecStart=/usr/bin/kiln watch --once\nWorkingDirectory=/srv/app\n"+
		"EnvironmentFile=-/etc/kiln/app.env\n")
	writeUnit(t, l.unit, "[Timer]\nOnUnitActiveSec=300s\n")
	if _, err := readInstalledUnit(l); err == nil || !strings.Contains(err.Error(), "/etc/kiln/app.env") {
		t.Errorf("err = %v, want the EnvironmentFile named", err)
	}
}

// (5) The program is XML-escaped in the plist; a wrapper's arguments beyond
// the command and --once are counted.
func TestAReinstallEscapesTheProgramAndNamesAWrappersArguments(t *testing.T) {
	a := reinstalling(t)
	in := installed()
	in.exe = "/opt/a&b/kiln-box"
	in.args = []string{"watch", "--once", "--profile", "ci"}
	notes, err := a.keepInstalled(in, installFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if p := a.plist(); !strings.Contains(p, "/opt/a&amp;b/kiln-box") {
		t.Errorf("the program is not escaped:\n%s", p)
	}
	notesSay(t, notes, "2 arguments")
}

// (6) An installed interval under a minute is raised to the floor, named.
func TestAReinstallHoldsTheIntervalFloor(t *testing.T) {
	a := reinstalling(t)
	in := installed()
	in.every = 30 * time.Second
	notes, err := a.keepInstalled(in, installFlags{})
	if err != nil {
		t.Fatal(err)
	}
	if a.every != time.Minute {
		t.Errorf("every = %s, want the minute floor", a.every)
	}
	notesSay(t, notes, "30s")
}

// Notes are one line each, with no control characters.
func TestReinstallNotesAreOneLine(t *testing.T) {
	if got := oneLine("PATH is /a\n/b\x1b[31m"); strings.ContainsAny(got, "\n\x1b") {
		t.Errorf("oneLine = %q", got)
	}
}

func writeInstalled(t *testing.T, a *agent) {
	t.Helper()
	if strings.HasSuffix(a.unit, ".plist") {
		writeUnit(t, a.unit, a.plist())
		return
	}
	writeUnit(t, a.servicePath(), a.service())
	writeUnit(t, a.unit, a.timer())
}

func installedPath(a *agent) string {
	if strings.HasSuffix(a.unit, ".plist") {
		return a.unit
	}
	return a.servicePath()
}

// (review 2, 1) A unit from before the engine record names its engine with
// DOCKER_HOST alone: that is the engine kept. A record and a DOCKER_HOST
// that differ refuse the install, naming both.
func TestAReinstallKeepsAnEngineNamedByDockerHostAlone(t *testing.T) {
	const other = "unix:///Users/me/.docker/run/docker.sock"
	stubDocker(t, other, nil)
	a := reinstalling(t)
	t.Setenv("DOCKER_HOST", "")
	in := installed()
	delete(in.env, containerguard.RecordVar)
	in.env["DOCKER_HOST"] = newColima
	if _, err := a.keepInstalled(in, installFlags{}); err != nil {
		t.Fatal(err)
	}
	if err := a.pinDocker(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a.env[containerguard.RecordVar] != newColima || a.env["DOCKER_HOST"] != newColima {
		t.Errorf("engine %q, DOCKER_HOST %q; want the unit's %q", a.env[containerguard.RecordVar], a.env["DOCKER_HOST"], newColima)
	}

	b := reinstalling(t)
	split := installed()
	split.env[containerguard.RecordVar], split.env["DOCKER_HOST"] = newColima, other
	if _, err := b.keepInstalled(split, installFlags{}); err == nil || !strings.Contains(err.Error(), newColima) ||
		!strings.Contains(err.Error(), other) {
		t.Errorf("err = %v, want both engines named", err)
	}
}

// (review 2, 2) KILN_REMOTE_URLS gets the credential check KILN_REMOTE_URL
// gets, naming the entry, never its URL.
func TestAReinstallRefusesARemoteURLsEntryWithACredential(t *testing.T) {
	a := reinstalling(t)
	in := installed()
	in.env["KILN_REMOTE_URLS"] = "/srv/other=https://github.com/example/other.git;/srv/app=https://tok:secret@github.com/example/app.git"
	_, err := a.keepInstalled(in, installFlags{})
	if err == nil || !strings.Contains(err.Error(), "KILN_REMOTE_URLS") || !strings.Contains(err.Error(), "/srv/app") ||
		strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v, want the entry for /srv/app refused, unprinted", err)
	}
}

// (review 2, 3) A wrapper's extra arguments may hold a token: how many are
// not carried over, and where to read them, never the arguments.
func TestAReinstallCountsAWrappersArgumentsWithoutPrintingThem(t *testing.T) {
	a := reinstalling(t)
	in := installed()
	in.exe = "/usr/local/bin/kiln-box"
	in.args = []string{"watch", "--once", "--token", "ghp_example"}
	notes, err := a.keepInstalled(in, installFlags{})
	if err != nil {
		t.Fatal(err)
	}
	notesSay(t, notes, "2 arguments")
	notesSay(t, notes, a.installedPath()) // the plist, or the systemd service: where ExecStart is
	for _, n := range notes {
		if strings.Contains(n, "ghp_example") || strings.Contains(n, "--token") {
			t.Errorf("a note prints the wrapper's arguments: %s", n)
		}
	}
}

// (review 2, 4) systemd allows blanks around '=' and several assignments on
// one Environment= line: read correctly, or the unit is refused. A line
// half understood is never copied.
func TestAReinstallReadsSystemdLinesWhole(t *testing.T) {
	read := func(service string) (installedUnit, error) {
		t.Helper()
		l := reinstalling(t)
		l.goos, l.unit, l.repo = "linux", filepath.Join(t.TempDir(), "de.klarlabs.kiln.app.timer"), "/srv/app"
		writeUnit(t, l.servicePath(), service)
		writeUnit(t, l.unit, "[Timer]\nOnUnitActiveSec=300s\n")
		return readInstalledUnit(l)
	}
	in, err := read("[Service]\nExecStart = /usr/bin/kiln watch --once\nWorkingDirectory = /srv/app\n" +
		"Environment=\"KILN_A=1\" \"KILN_B=two words\" KILN_C=3\n")
	if err != nil {
		t.Fatal(err)
	}
	if in.exe != "/usr/bin/kiln" || in.env["KILN_A"] != "1" || in.env["KILN_B"] != "two words" || in.env["KILN_C"] != "3" {
		t.Errorf("read %+v", in)
	}
	for name, service := range map[string]string{
		"EnvironmentFile with blanks": "[Service]\nExecStart=/usr/bin/kiln watch --once\nWorkingDirectory=/srv/app\nEnvironmentFile = /etc/kiln/app.env\n",
		"an unclosed quote":           "[Service]\nExecStart=/usr/bin/kiln watch --once\nWorkingDirectory=/srv/app\nEnvironment=\"KILN_A=1\n",
		"a word without =":            "[Service]\nExecStart=/usr/bin/kiln watch --once\nWorkingDirectory=/srv/app\nEnvironment=KILN_A=1 stray\n",
	} {
		if _, err := read(service); err == nil {
			t.Errorf("%s: read, want the unit refused", name)
		}
	}
}
