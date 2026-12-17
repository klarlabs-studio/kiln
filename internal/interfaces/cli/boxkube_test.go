package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// operatorKube gives the test a HOME of its own holding a kubeconfig whose
// current context is production, as on the machine #181 was found on, and
// exports it from the "installing shell". Nothing here reads the real ~/.kube.
func operatorKube(t *testing.T) (home, prod string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	prod = filepath.Join(home, ".kube", "config")
	if err := os.MkdirAll(filepath.Dir(prod), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prod, []byte("current-context: production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", prod)
	t.Setenv(execx.KubeconfigOptIn, "")
	return home, prod
}

func testAgent(t *testing.T) *agent {
	t.Helper()
	a, err := newAgent(t.TempDir(), 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func plistHas(unit, key, value string) bool {
	return strings.Contains(unit, "<key>"+key+"</key><string>"+xmlText(value)+"</string>")
}

func serviceHas(unit, key, value string) bool {
	return strings.Contains(unit, `Environment="`+key+"="+value+`"`)
}

// A launchd agent or systemd unit without KUBECONFIG runs every kubectl and
// helm a gate or task calls against ~/.kube/config and its current context
// (#181). The unit pins an empty kubeconfig, and the installing shell's own
// KUBECONFIG is not what it pins.
func TestBoxInstallPinsAKubeconfigThatNamesNoCluster(t *testing.T) {
	_, prod := operatorKube(t)
	a := testAgent(t)

	plist, service := a.plist(), a.service()
	if !plistHas(plist, "KUBECONFIG", os.DevNull) {
		t.Errorf("plist does not pin KUBECONFIG=%s:\n%s", os.DevNull, plist)
	}
	if !serviceHas(service, "KUBECONFIG", os.DevNull) {
		t.Errorf("service does not pin KUBECONFIG=%s:\n%s", os.DevNull, service)
	}
	for _, unit := range []string{plist, service} {
		if strings.Contains(unit, prod) || strings.Contains(unit, ".kube") {
			t.Errorf("the operator's kubeconfig reached the unit:\n%s", unit)
		}
		if strings.Contains(unit, execx.KubeconfigOptIn) {
			t.Errorf("a unit installed without --kubeconfig opts in:\n%s", unit)
		}
	}
}

// A KILN_KUBECONFIG exported in the installing shell is not an opt-in: only
// the flag, named on the install command line, is.
func TestBoxInstallDoesNotCarryAnOptInFromTheShell(t *testing.T) {
	_, prod := operatorKube(t)
	t.Setenv(execx.KubeconfigOptIn, prod)
	a := testAgent(t)
	if strings.Contains(a.plist(), prod) || strings.Contains(a.service(), prod) {
		t.Errorf("the shell's KILN_KUBECONFIG reached the unit:\n%s", a.plist())
	}
}

// The documented opt-in: a box that needs one cluster (a k8s:// signer, a
// test cluster) is installed with --kubeconfig naming a least-privilege file.
// The unit records it, and kiln hands its trusted runs that file and no other.
func TestBoxInstallRecordsAnExplicitKubeconfig(t *testing.T) {
	home, _ := operatorKube(t)
	signer := filepath.Join(home, "kiln", "signer.kubeconfig")
	if err := os.MkdirAll(filepath.Dir(signer), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(signer, []byte("current-context: test-signer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := testAgent(t)
	if err := a.useKubeconfig(signer); err != nil {
		t.Fatal(err)
	}

	plist, service := a.plist(), a.service()
	for _, key := range []string{"KUBECONFIG", execx.KubeconfigOptIn} {
		if !plistHas(plist, key, signer) {
			t.Errorf("plist lacks %s=%s:\n%s", key, signer, plist)
		}
		if !serviceHas(service, key, signer) {
			t.Errorf("service lacks %s=%s:\n%s", key, signer, service)
		}
	}
}

// The opt-in is for a dedicated file. The operator's default kubeconfig, by
// any name, is exactly what #181 keeps boxes away from.
func TestBoxInstallRefusesTheOperatorsDefaultKubeconfig(t *testing.T) {
	home, prod := operatorKube(t)
	link := filepath.Join(home, "looks-dedicated.kubeconfig")
	if err := os.Symlink(prod, link); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(home, "hardlinked.kubeconfig")
	if err := os.Link(prod, hard); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(home, "test.kubeconfig")
	if err := os.WriteFile(other, []byte("current-context: kind\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Another of the operator's kubeconfigs, beside the default one: no
	// better for being named differently (review of #225).
	admin := filepath.Join(home, ".kube", "prod-admin.yaml")
	if err := os.WriteFile(admin, []byte("current-context: prod-admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	intoKube := filepath.Join(home, "signer.kubeconfig")
	if err := os.Symlink(admin, intoKube); err != nil {
		t.Fatal(err)
	}
	// A copy of the default kubeconfig, outside ~/.kube.
	copied := filepath.Join(home, "copied.kubeconfig")
	if err := os.WriteFile(copied, []byte("current-context: production\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, path := range map[string]string{
		"default":              prod,
		"symlink":              link,
		"hard link":            hard,
		"list":                 other + string(os.PathListSeparator) + prod,
		"in ~/.kube":           admin,
		"symlink into ~/.kube": intoKube,
		"copy of the default":  copied,
		"missing":              filepath.Join(home, "nope.kubeconfig"),
		"directory":            filepath.Join(home, ".kube"),
	} {
		t.Run(name, func(t *testing.T) {
			a := testAgent(t)
			if err := a.useKubeconfig(path); err == nil {
				t.Fatalf("--kubeconfig %s accepted", path)
			}
			if v := a.env["KUBECONFIG"]; v != os.DevNull {
				t.Errorf("a refused opt-in left KUBECONFIG=%q", v)
			}
			if _, ok := a.env[execx.KubeconfigOptIn]; ok {
				t.Errorf("a refused opt-in was recorded")
			}
		})
	}
}

// writeBoxUnit installs a fake launchd or systemd unit under home with the
// given environment lines, already rendered for the format.
func writeBoxUnit(t *testing.T, home, name, format, env string) {
	t.Helper()
	var path, body string
	switch format {
	case "plist":
		path = filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+name+".plist")
		body = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
  <key>Label</key><string>` + boxLabelPrefix + name + `</string>
  <key>WorkingDirectory</key><string>/srv/` + name + `</string>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>/usr/bin</string>` + env + `</dict>
  <key>StartInterval</key><integer>300</integer>
</dict>
</plist>
`
	case "service":
		path = filepath.Join(home, ".config", "systemd", "user", boxLabelPrefix+name+".service")
		body = "[Service]\nType=oneshot\nWorkingDirectory=/srv/" + name + "\nEnvironment=PATH=/usr/bin\n" + env
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Doctor reads every installed box's unit and flags one whose environment
// leads kubectl and helm to ~/.kube/config: no KUBECONFIG (seven of fifteen
// boxes on the machine #181 was found on), an empty one, or one that names
// the default file directly, in a list, or as the opt-in.
func TestDoctorFlagsABoxThatCanReachTheDefaultKubeconfig(t *testing.T) {
	home, prod := operatorKube(t)
	writeBoxUnit(t, home, "unpinned", "plist", "")
	writeBoxUnit(t, home, "empty", "plist", "<key>KUBECONFIG</key><string></string>")
	writeBoxUnit(t, home, "named", "plist", "<key>KUBECONFIG</key><string>"+prod+"</string>")
	writeBoxUnit(t, home, "listed", "service", `Environment="KUBECONFIG=/etc/kind.yaml:`+prod+`"`+"\n")
	writeBoxUnit(t, home, "optin", "service",
		"Environment=\"KUBECONFIG=/etc/a\"\nEnvironment=\""+execx.KubeconfigOptIn+"="+prod+"\"\n")
	// Added by hand before #181: the new kiln gives its runs /dev/null, so a
	// k8s:// signer there silently reaches no cluster.
	writeBoxUnit(t, home, "handadded", "plist", "<key>KUBECONFIG</key><string>/etc/kiln/signer.yaml</string>")
	// Several assignments on one Environment= line, as systemd allows.
	writeBoxUnit(t, home, "oneline", "service", `Environment="A=1" KUBECONFIG=`+prod+"\n")
	// An EnvironmentFile= overrides the unit's own pin.
	envFile := filepath.Join(home, "box.env")
	if err := os.WriteFile(envFile, []byte("# box\nKUBECONFIG="+prod+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeBoxUnit(t, home, "envfile", "service",
		"Environment=KUBECONFIG=/dev/null\nEnvironmentFile=-"+filepath.Join(home, "missing.env")+"\nEnvironmentFile="+envFile+"\n")
	writeBoxUnit(t, home, "pinned", "plist", "<key>KUBECONFIG</key><string>"+os.DevNull+"</string>")
	writeBoxUnit(t, home, "signer", "service",
		"Environment=\"KUBECONFIG=/etc/kiln/signer\"\nEnvironment=\""+execx.KubeconfigOptIn+"=/etc/kiln/signer\"\n")

	var r doctorReport
	r.checkBoxKube(home)
	out := r.String()

	for _, name := range []string{"unpinned", "empty", "named", "listed", "optin", "handadded", "oneline", "envfile"} {
		if !hasLine(out, "warn", "box "+name+":") {
			t.Errorf("doctor did not flag box %s:\n%s", name, out)
		}
	}
	for _, name := range []string{"pinned", "signer"} {
		if !hasLine(out, "ok", "box "+name+":") {
			t.Errorf("doctor did not clear box %s:\n%s", name, out)
		}
	}
	if !strings.Contains(out, "kiln box install") {
		t.Errorf("doctor should name the fix:\n%s", out)
	}
	// The default file exists, and boxes run as this user: a step that names
	// it reads it whatever the environment says. Doctor says so.
	if !hasLine(out, "warn", "~/.kube/config exists") {
		t.Errorf("doctor should say the default kubeconfig is on this account:\n%s", out)
	}
}

// No boxes and no default kubeconfig: nothing to say.
func TestDoctorIsQuietAboutClusterAccessWithNothingToReach(t *testing.T) {
	var r doctorReport
	r.checkBoxKube(t.TempDir())
	if out := r.String(); out != "" {
		t.Errorf("doctor reported on an empty home:\n%s", out)
	}
}

// A k8s:// signing key is read through a kubeconfig, and kiln hands cosign
// only the opted-in one. Whether this repository's box has one is in its
// unit, not in the shell doctor runs from: exporting KILN_KUBECONFIG there
// must not turn the check green (review of #225).
func TestDoctorSaysAK8sSignerBoxNeedsAnOptedInKubeconfig(t *testing.T) {
	home, _ := operatorKube(t)
	t.Setenv(execx.KubeconfigOptIn, "/etc/kiln/from-the-shell")
	repo := filepath.Join(home, "srv", "app")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"app.plist")
	write := func(env string) {
		t.Helper()
		body := `<plist version="1.0"><dict>
  <key>WorkingDirectory</key><string>` + repo + `</string>
  <key>EnvironmentVariables</key>
  <dict><key>KUBECONFIG</key><string>` + os.DevNull + `</string>` + env + `</dict>
</dict></plist>`
		if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(unit, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var r doctorReport
	r.checkK8sSignerKube(home, repo)
	if out := r.String(); strings.Contains(out, "warn") || !hasLine(out, "?", "no box is installed") {
		t.Errorf("with no box for the repository doctor should say so, not warn:\n%s", out)
	}

	write("")
	r = doctorReport{}
	r.checkK8sSignerKube(home, repo)
	if out := r.String(); !hasLine(out, "warn", "box app:") || !strings.Contains(out, "--kubeconfig") {
		t.Errorf("the shell's KILN_KUBECONFIG hid a box unit without one:\n%s", out)
	}

	write("<key>" + execx.KubeconfigOptIn + "</key><string>/etc/kiln/signer</string>")
	r = doctorReport{}
	r.checkK8sSignerKube(home, repo)
	if out := r.String(); !hasLine(out, "ok", "/etc/kiln/signer") || strings.Contains(out, "warn") {
		t.Errorf("doctor did not clear the opted-in box:\n%s", out)
	}
}

// Reinstalling a signer box without --kubeconfig drops its opt-in. Install
// reads the unit it is about to replace and says so.
func TestBoxReinstallNoticesADroppedOptIn(t *testing.T) {
	operatorKube(t)
	a := testAgent(t)
	prior := testAgent(t)
	prior.unit = a.unit
	signer := filepath.Join(t.TempDir(), "signer.kubeconfig")
	if err := os.WriteFile(signer, []byte("current-context: signer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prior.useKubeconfig(signer); err != nil {
		t.Fatal(err)
	}
	path, body := a.unit, prior.plist()
	if a.goos == "linux" {
		path, body = a.servicePath(), prior.service()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := a.previousOptIn(); got != signer {
		t.Errorf("previousOptIn = %q, want %q", got, signer)
	}
	if err := a.useKubeconfig(signer); err != nil {
		t.Fatal(err)
	}
	if got := a.previousOptIn(); got != "" {
		t.Errorf("a reinstall that keeps the opt-in reported it dropped: %q", got)
	}
}

// systemd allows several assignments on one Environment= line, quoted or
// not, and EnvironmentFile= lines that override them.
func TestUnitEnvironmentReadsSystemdTheWaySystemdDoes(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "box.env")
	if err := os.WriteFile(envFile, []byte("; comment\nB='from file'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(dir, "x.service")
	body := "[Service]\nEnvironment=\"A=one two\" B=2 'C=th\"ree' D=a\\ b\nEnvironmentFile=-/nonexistent/x.env\nEnvironmentFile=" + envFile + "\n"
	if err := os.WriteFile(unit, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := unitEnvironment(unit)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"A": "one two", "B": "from file", "C": `th"ree`, "D": "a b"} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q (all: %v)", k, env[k], want, env)
		}
	}
}

// hasLine reports a report line at the given level containing want.
func hasLine(out, level, want string) bool {
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), level) && strings.Contains(line, want) {
			return true
		}
	}
	return false
}
