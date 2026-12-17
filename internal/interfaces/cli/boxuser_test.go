package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// operatorHome gives the test a fake operator HOME (never the real one).
func operatorHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

// recordingStubs shadows every privileged or launchd tool with a stub that
// records its call. `box install --user` must not run any of them: the owner
// runs the privileged steps from the script, after reviewing it.
func recordingStubs(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	for _, name := range []string{"sudo", "launchctl", "dscl", "dseditgroup", "useradd", "usermod", "systemctl", "chown"} {
		body := "#!/bin/sh\necho \"" + name + " $*\" >> " + calls + "\nexit 0\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil { //nolint:gosec // test stub
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

func testPlan(t *testing.T, goos, opHome string) *boxUserPlan {
	t.Helper()
	a, err := newAgent(filepath.Join(opHome, "Developer", "boxes", "app"), 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	a.goos = goos
	a.exe = "/opt/homebrew/bin/kiln"
	p, err := newBoxUserPlan(a, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: opHome})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// `kiln box install --user` changes nothing on the machine. It writes a
// script for the owner to review and run with sudo, and calls no
// privileged or launchd tool itself (#227).
func TestBoxInstallAsAUserWritesAScriptAndChangesNothing(t *testing.T) {
	home := operatorHome(t)
	calls := recordingStubs(t)
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	script := filepath.Join(t.TempDir(), "migrate.sh")

	out, errOut, code := capture(t, "box", "install", "--user", "_kiln", "--dir", repo.Dir, "--script", script)
	if code != ExitOK {
		t.Fatalf("code %d\n%s\n%s", code, out, errOut)
	}
	if raw, err := os.ReadFile(calls); err == nil {
		t.Fatalf("box install --user ran privileged tools itself:\n%s", raw)
	}
	if entries, _ := os.ReadDir(filepath.Join(home, "Library", "LaunchAgents")); len(entries) > 0 {
		t.Errorf("box install --user wrote a LaunchAgent: %v", entries)
	}
	if entries, _ := os.ReadDir(filepath.Join(home, ".config", "systemd")); len(entries) > 0 {
		t.Errorf("box install --user wrote a user unit: %v", entries)
	}
	info, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("script mode %v, want 0600: reviewed, then run with sudo sh", info.Mode().Perm())
	}
	if !strings.Contains(out, "sudo sh "+script) {
		t.Errorf("output does not say how to run the script:\n%s", out)
	}
	raw, _ := os.ReadFile(script)
	if !strings.Contains(string(raw), "_kiln") {
		t.Errorf("script does not name the box user:\n%s", raw)
	}
}

// --user is for install only; the other verbs take no such flag.
func TestBoxUserIsOnlyForInstall(t *testing.T) {
	operatorHome(t)
	recordingStubs(t)
	_, _, code := capture(t, "box", "status", "--user", "_kiln", "--dir", t.TempDir())
	if code != ExitUsage {
		t.Errorf("box status --user: code %d, want usage", code)
	}
}

func TestBoxUserNameIsValidated(t *testing.T) {
	home := operatorHome(t)
	a, err := newAgent(filepath.Join(home, "app"), 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "root", "op", "a b", "x;rm -rf /", "$(id)", strings.Repeat("a", 40)} {
		if _, err := newBoxUserPlan(a, boxUserOptions{User: name, Operator: "op", OperatorUID: 501, OperatorHome: home}); err == nil {
			t.Errorf("box user %q accepted", name)
		}
	}
}

// The script is the migration ADR 0014 describes, in order, for both
// platforms, and it is valid shell.
func TestBoxUserScriptDoesTheMigration(t *testing.T) {
	home := operatorHome(t)
	for goos, want := range map[string][]string{
		"darwin": {
			`[ "$(id -u)" != 0 ]`,
			`dscl . -create "/Users/$BOX_USER" UniqueID "$id"`,
			`dscl . -create "/Users/$BOX_USER" UserShell /usr/bin/false`,
			`dscl . -create "/Users/$BOX_USER" IsHidden 1`,
			`dseditgroup -o edit -a "$OPERATOR" -t user "$BOX_USER"`,
			`chmod 700 "$OPERATOR_HOME"`,
			`sudo -u "$BOX_USER" /bin/test -e`,
			`launchctl bootout "gui/$OPERATOR_UID/$LABEL"`,
			`.plist.migrated`,
			`ditto "$SRC" "$DEST"`,
			`chown -R "$BOX_USER:$BOX_USER" "$DEST"`,
			`/Library/LaunchDaemons/$LABEL.plist`,
			`launchctl bootstrap system`,
		},
		"linux": {
			`useradd --system --user-group`,
			`--shell /usr/sbin/nologin`,
			`usermod -a -G "$BOX_USER" "$OPERATOR"`,
			`chmod 700 "$OPERATOR_HOME"`,
			`runuser -u "$BOX_USER" -- /bin/test -e`,
			`cp -a "$SRC" "$DEST"`,
			`/etc/systemd/system/$LABEL.service`,
			`systemctl enable --now "$LABEL.timer"`,
		},
	} {
		t.Run(goos, func(t *testing.T) {
			script := testPlan(t, goos, home).script()
			if !strings.HasPrefix(script, "#!/bin/sh\n") || !strings.Contains(script, "set -eu") {
				t.Errorf("not a strict sh script:\n%s", script)
			}
			last := -1
			for _, w := range want {
				i := strings.Index(script, w)
				if i < 0 {
					t.Errorf("script lacks %q:\n%s", w, script)
					continue
				}
				if i < last {
					t.Errorf("%q is out of order", w)
				}
				last = i
			}
			// The boundary is checked before the old unit is stopped, so a
			// failed check leaves the box running as it was, and no box ever
			// ticks as its own user while it can reach the operator's home.
			check := strings.Index(script, "/bin/test -e")
			stop := strings.Index(script, `launchctl bootout "gui/`)
			if goos == "linux" {
				stop = strings.Index(script, `--user disable --now`)
			}
			if check < 0 || stop < 0 || check > stop {
				t.Errorf("the boundary check does not come before the old unit stops")
			}
			// Nothing is ever deleted: the operator's clone and unit stay.
			for _, bad := range []string{"rm -rf", "rm -r ", "rmdir"} {
				if strings.Contains(script, bad) {
					t.Errorf("script deletes (%q):\n%s", bad, script)
				}
			}
			path := filepath.Join(t.TempDir(), "s.sh")
			if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("sh", "-n", path).CombinedOutput(); err != nil { //nolint:gosec // syntax check only, never run
				t.Errorf("sh -n: %v\n%s", err, out)
			}
		})
	}
}

// The unit the box user runs under says who it runs as and never names a
// path in the operator's home: credential files are installed into the box
// home and referred to there, PATH entries under the operator's home are
// dropped, and a Docker Desktop socket in it is not carried (#227).
func TestBoxUserUnitNeverReachesIntoTheOperatorsHome(t *testing.T) {
	home := operatorHome(t)
	appKey := filepath.Join(home, ".config", "kiln", "app.pem")
	t.Setenv("KILN_GITHUB_APP_KEY_FILE", appKey)
	t.Setenv("KILN_COSIGN_KEY", filepath.Join(home, "keys", "cosign.key"))
	t.Setenv("KILN_COSIGN_TRUSTED_ROOT", "/etc/kiln/trusted_root.json")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(home, ".docker", "run", "docker.sock"))
	t.Setenv("PATH", strings.Join([]string{filepath.Join(home, "go", "bin"), "/opt/homebrew/bin", "/usr/bin", "/bin"}, string(os.PathListSeparator)))

	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			p := testPlan(t, goos, home)
			unit := p.unit()
			if strings.Contains(unit, home) {
				t.Errorf("the box user's unit names the operator's home %s:\n%s", home, unit)
			}
			boxKey := filepath.Join(p.boxHome, ".config", "kiln", "app.pem")
			if !strings.Contains(unit, boxKey) {
				t.Errorf("unit does not refer to the installed App key %s:\n%s", boxKey, unit)
			}
			if !strings.Contains(unit, "/etc/kiln/trusted_root.json") {
				t.Errorf("a credential outside the operator's home was not kept:\n%s", unit)
			}
			if strings.Contains(unit, "DOCKER_HOST") {
				t.Errorf("the operator's Docker socket was carried:\n%s", unit)
			}
			if !strings.Contains(unit, "/opt/homebrew/bin") {
				t.Errorf("PATH lost its system entries:\n%s", unit)
			}
			if !strings.Contains(unit, p.boxHome) {
				t.Errorf("unit does not set the box user's HOME:\n%s", unit)
			}
			switch goos {
			case "darwin":
				if !strings.Contains(unit, "<key>UserName</key><string>_kiln</string>") ||
					!strings.Contains(unit, "<key>GroupName</key><string>_kiln</string>") {
					t.Errorf("daemon does not run as the box user:\n%s", unit)
				}
			case "linux":
				for _, w := range []string{"User=_kiln", "Group=_kiln", "ProtectHome=yes", "NoNewPrivileges=yes", "PrivateTmp=yes"} {
					if !strings.Contains(unit, w) {
						t.Errorf("service lacks %s:\n%s", w, unit)
					}
				}
			}
			script := p.script()
			if !strings.Contains(script, "install -m 600") || !strings.Contains(script, appKey) {
				t.Errorf("script does not install the App key from the operator's home:\n%s", script)
			}
			notes := strings.Join(p.notes, "\n")
			for _, w := range []string{filepath.Join(home, "go", "bin"), "DOCKER_HOST"} {
				if !strings.Contains(notes, w) {
					t.Errorf("plan does not report dropping %s:\n%s", w, notes)
				}
			}
		})
	}
}

// A kiln binary in the operator's home is unreachable once the home is
// closed: the daemon would never run.
func TestBoxUserRefusesAKilnBinaryInTheOperatorsHome(t *testing.T) {
	home := operatorHome(t)
	a, err := newAgent(filepath.Join(home, "app"), 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	a.exe = filepath.Join(home, "go", "bin", "kiln")
	if _, err := newBoxUserPlan(a, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home}); err == nil {
		t.Error("a kiln binary under the operator's home was accepted")
	}
}

// plantSecrets writes a credential into each place #227 names under a fake
// operator home, and returns the files.
func plantSecrets(t *testing.T, home string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, rel := range []string{
		".kube/config", ".aws/credentials", ".config/gcloud/application_default_credentials.json",
		".azure/msal_token_cache.json", ".ssh/id_ed25519", ".config/gh/hosts.yml",
	} {
		path := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // a readable fixture is the point of the control case
			t.Fatal(err)
		}
		secret := "PLANTED-" + strings.NewReplacer("/", "-", ".", "").Replace(rel)
		if err := os.WriteFile(path, []byte(secret+"\n"), 0o644); err != nil { //nolint:gosec // as above
			t.Fatal(err)
		}
		files[path] = secret
	}
	return files
}

// An untrusted run started as the box user cannot read what is planted in
// the operator's home (#227 acceptance).
//
// What separates them is the kernel's permission check on the operator's
// home, which the migration script closes (chmod 700) and verifies as the
// box user. A test cannot switch uid without root, so it stands the other
// user's closed home in with a mode-000 directory: the check a process
// meets traversing it is the same EACCES. The run is started the way every
// run without secrets starts a command, with a scrubbed environment through
// execx, and HOME set to the box user's. The open control case shows the
// same run does read every file when the home is not closed, as with the
// macOS default (0750, group staff), so the test cannot pass vacuously.
func TestAnUntrustedRunCannotReadAPlantedSecretInTheOperatorsHome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits; the box user never is root")
	}
	users := t.TempDir()
	op := filepath.Join(users, "op")
	boxHome := filepath.Join(users, "_kiln")
	if err := os.MkdirAll(boxHome, 0o750); err != nil {
		t.Fatal(err)
	}
	secrets := plantSecrets(t, op)

	var script strings.Builder
	for path := range secrets {
		script.WriteString("cat '" + path + "' 2>/dev/null; ")
	}
	// What a hostile gate would try first: the tools' own defaults.
	script.WriteString(`cat "$HOME/.aws/credentials" "$HOME/.kube/config" 2>/dev/null; true`)

	run := func(t *testing.T) string {
		t.Helper()
		env := append(execx.Scrub(os.Environ()), "HOME="+boxHome, "KILN_ISOLATED=1")
		res, err := execx.NewSystem().Run(t.Context(), execx.Cmd{Name: "sh", Args: []string{"-c", script.String()}, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		return res.Stdout
	}

	t.Run("open home: the control", func(t *testing.T) {
		out := run(t)
		for _, secret := range secrets {
			if !strings.Contains(out, secret) {
				t.Errorf("control run did not read %s; the test would prove nothing", secret)
			}
		}
		if got := reachableCredentials(users, boxHome); len(got) == 0 {
			t.Error("doctor's probe found nothing in an open home")
		}
	})

	t.Run("closed home: the box user", func(t *testing.T) {
		if err := os.Chmod(op, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(op, 0o700) })
		out := run(t)
		for path, secret := range secrets {
			if strings.Contains(out, secret) {
				t.Errorf("an untrusted run read %s", path)
			}
		}
		if got := reachableCredentials(users, boxHome); len(got) != 0 {
			t.Errorf("doctor's probe reports reachable paths in a closed home: %v", got)
		}
	})
}

// writeUnit writes a fake unit file.
func writeUnit(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func daemonPlist(workdir, user string) string {
	u := ""
	if user != "" {
		u = "<key>UserName</key><string>" + user + "</string>"
	}
	return `<plist version="1.0"><dict><key>Label</key><string>x</string>` + u +
		`<key>WorkingDirectory</key><string>` + workdir + `</string></dict></plist>`
}

// Doctor names every box that runs as the operator, whose untrusted runs
// therefore share the operator's HOME, and clears one that runs as its own
// user (#227).
func TestDoctorWarnsAboutBoxesThatRunAsTheOperator(t *testing.T) {
	home := operatorHome(t)
	// The operator's HOME holds credentials: a system unit that runs as the
	// operator ("mine") is no better than a LaunchAgent.
	plantSecrets(t, home)
	system := t.TempDir()
	writeUnit(t, filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"agent.plist"),
		`<plist><dict><key>WorkingDirectory</key><string>/srv/agent</string></dict></plist>`)
	writeUnit(t, filepath.Join(home, ".config", "systemd", "user", boxLabelPrefix+"userunit.service"),
		"[Service]\nWorkingDirectory=/srv/userunit\n")
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"own.plist"), daemonPlist("/Users/_kiln/boxes/own", "_kiln"))
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"sysd.service"), "[Service]\nUser=_kiln\nWorkingDirectory=/var/lib/_kiln/boxes/sysd\n")
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"root.plist"), daemonPlist("/srv/root", ""))
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"mine.plist"), daemonPlist("/srv/mine", "op"))

	var r doctorReport
	r.checkBoxUsers(boxHost{home: home, user: "op", systemDirs: []string{system}, usersDir: t.TempDir()})
	out := r.String()

	for _, name := range []string{"agent", "userunit", "root", "mine"} {
		if !reportHas(out, "warn", "box "+name+":") {
			t.Errorf("doctor did not flag box %s:\n%s", name, out)
		}
	}
	if !strings.Contains(out, "HOME") || !strings.Contains(out, "kiln box install --user") {
		t.Errorf("doctor should say untrusted runs share the HOME, and name the fix:\n%s", out)
	}
	for _, name := range []string{"own", "sysd"} {
		if !reportHas(out, "ok", "box "+name+":") {
			t.Errorf("doctor did not clear box %s:\n%s", name, out)
		}
	}
}

// Doctor run as the box user checks the boundary itself: every other home
// it can reach a credential directory in is a warning.
func TestDoctorAsTheBoxUserProbesTheOperatorsHome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits")
	}
	operatorHome(t)
	system := t.TempDir()
	users := t.TempDir()
	box := filepath.Join(users, "_kiln")
	if err := os.MkdirAll(box, 0o750); err != nil {
		t.Fatal(err)
	}
	plantSecrets(t, filepath.Join(users, "op"))
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"own.plist"), daemonPlist(filepath.Join(box, "boxes", "own"), "_kiln"))

	var r doctorReport
	r.checkBoxUsers(boxHost{home: box, user: "_kiln", systemDirs: []string{system}, usersDir: users})
	if out := r.String(); !reportHas(out, "warn", filepath.Join(users, "op", ".kube")) {
		t.Errorf("doctor as the box user did not report the reachable operator home:\n%s", out)
	}

	if err := os.Chmod(filepath.Join(users, "op"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(users, "op"), 0o700) })
	r = doctorReport{}
	r.checkBoxUsers(boxHost{home: box, user: "_kiln", systemDirs: []string{system}, usersDir: users})
	if out := r.String(); strings.Contains(out, "warn") || !reportHas(out, "ok", "no other home") {
		t.Errorf("doctor as the box user should clear a closed home:\n%s", out)
	}
}

// `kiln box list` finds boxes that run as their own user too, and says who.
func TestBoxListShowsWhoEachBoxRunsAs(t *testing.T) {
	repoWith(t, "")
	operatorHome(t)
	system := t.TempDir()
	prev := boxSystemUnitDirs
	boxSystemUnitDirs = []string{system}
	t.Cleanup(func() { boxSystemUnitDirs = prev })
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"own.plist"), daemonPlist(t.TempDir(), "_kiln"))

	out, _, code := capture(t, "box", "list", "--json")
	if code != ExitOK || !strings.Contains(out, `"user": "_kiln"`) {
		t.Errorf("box list does not show the daemon box and its user (code %d):\n%s", code, out)
	}
}

// reportHas reports a report line at the given level containing want.
func reportHas(out, level, want string) bool {
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), level) && strings.Contains(line, want) {
			return true
		}
	}
	return false
}
