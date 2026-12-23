package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
)

// boxSocket is the socket of an engine the box user _kiln-app starts in its
// own home, as colima does.
const boxSocket = "unix:///Users/_kiln-app/.colima/default/docker.sock"

// planWith is the box-user plan for a box installed with env, with o's
// options for the move.
func planWith(t *testing.T, goos string, env map[string]string, o boxUserOptions) (*boxUserPlan, error) {
	t.Helper()
	home := operatorHome(t)
	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
	all := baseEnv(home)
	for k, v := range env {
		all[k] = v
	}
	shell := installedAgent(t, goos, home, filepath.Join(home, "Developer", "boxes", "app"), all, false, 5*time.Minute)
	o.User, o.Operator, o.OperatorUID, o.OperatorHome = "_kiln-app", "op", 501, home
	if o.BoxHome == "" && goos == "darwin" {
		o.BoxHome = "/Users/_kiln-app"
	}
	if goos == "linux" && o.BoxHome == "" {
		o.BoxHome = "/var/lib/_kiln-app"
	}
	return newBoxUserPlan(shell, o)
}

// M2 (ADR 0017): the engine a box user will start in its own home can be
// pinned when the box moves, before that user exists: DOCKER_HOST and the
// record boot checks it against are that socket, whatever the operator's
// unit said.
func TestTheMoveCanPinAnEngineTheBoxUserWillStart(t *testing.T) {
	for goos, socket := range map[string]string{
		"darwin": boxSocket,
		"linux":  "unix:///var/lib/_kiln-app/.colima/default/docker.sock",
	} {
		t.Run(goos, func(t *testing.T) {
			p, err := planWith(t, goos, map[string]string{"DOCKER_HOST": "unix:///var/run/other.sock"},
				boxUserOptions{DockerHost: socket})
			if err != nil {
				t.Fatal(err)
			}
			if p.daemon.env["DOCKER_HOST"] != socket || p.daemon.env[containerguard.RecordVar] != socket {
				t.Errorf("unit pins DOCKER_HOST=%q, %s=%q; want %s for both",
					p.daemon.env["DOCKER_HOST"], containerguard.RecordVar, p.daemon.env[containerguard.RecordVar], socket)
			}
			if !strings.Contains(p.unit(), socket) {
				t.Errorf("the unit does not name the engine:\n%s", p.unit())
			}
		})
	}
}

// Only a unix socket in the box user's own home, or the default socket,
// which root controls, and not with --without-docker.
func TestTheMoveRefusesAnEngineTheBoxUserWouldNotOwn(t *testing.T) {
	for name, c := range map[string]struct {
		host    string
		without bool
	}{
		"not a unix socket":      {host: "tcp://127.0.0.1:2375"},
		"a relative path":        {host: "unix://docker.sock"},
		"another user's home":    {host: "unix:///Users/_kiln-other/.colima/default/docker.sock"},
		"the operator's home":    {host: "unix://HOME/.colima/default/docker.sock"},
		"a path that climbs out": {host: "unix:///Users/_kiln-app/../op/.colima/docker.sock"},
		"a control character":    {host: "unix:///Users/_kiln-app/d\x1b.sock"},
		"an unclean path":        {host: "unix:///Users/_kiln-app/./.colima/default/docker.sock"},
		"a bare path, no scheme": {host: "/Users/_kiln-app/.colima/default/docker.sock"},
		"with --without-docker":  {host: boxSocket, without: true},
	} {
		t.Run(name, func(t *testing.T) {
			host := strings.Replace(c.host, "HOME", os.Getenv("HOME"), 1)
			if _, err := planWith(t, "darwin", nil, boxUserOptions{DockerHost: host, WithoutDocker: c.without}); err == nil {
				t.Errorf("accepted %q", host)
			}
		})
	}
	if _, err := planWith(t, "darwin", nil, boxUserOptions{DockerHost: containerguard.DefaultHost}); err != nil {
		t.Errorf("refused the default socket: %v", err)
	}
}

// The engine of a user the script only now creates cannot answer yet: the
// preflight then warns and says what to start, instead of refusing; boot
// keeps trusted runs waiting while a declared engine does not answer. An
// engine that is there must still be the box user's to write.
func TestThePreflightWaitsForAnEngineNotStartedYet(t *testing.T) {
	p, err := planWith(t, "darwin", nil, boxUserOptions{DockerHost: boxSocket})
	if err != nil {
		t.Fatal(err)
	}
	script := p.script()
	from, to := strings.Index(script, "# 8."), strings.Index(script, "# 9.")
	if from < 0 || to < from {
		t.Fatal("no preflight")
	}
	pre := script[from:to]
	for _, want := range []string{
		`if as_box /bin/test -e "$DOCKER_SOCKET"; then`,
		`as_box /bin/test -w "$DOCKER_SOCKET" || die`,
		`as_box /bin/test -S "$DOCKER_SOCKET" || die`,
		`warn "no engine answers at $DOCKER_SOCKET yet`,
	} {
		if !strings.Contains(pre, want) {
			t.Errorf("preflight lacks %q:\n%s", want, pre)
		}
	}
	if strings.Contains(pre, `die "$BOX_USER reaches no Docker engine`) {
		t.Errorf("preflight still refuses an engine not started yet:\n%s", pre)
	}
}

// unitPATH and oldSocket are what a moved box's unit holds before a repin.
const (
	unitPATH  = "/opt/homebrew/bin:/usr/bin:/bin"
	oldSocket = "unix:///Users/_kiln-app/.lima/docker/sock/docker.sock"
)

// daemonBox writes a moved box's system unit for a checkout and returns
// the checkout and the unit.
func daemonBox(t *testing.T, ext string) (repo, unit, label string) {
	t.Helper()
	system := t.TempDir()
	prev := boxSystemUnitDirs
	boxSystemUnitDirs = []string{system}
	t.Cleanup(func() { boxSystemUnitDirs = prev })
	repo = filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(repo, 0o750); err != nil {
		t.Fatal(err)
	}
	label = boxLabelPrefix + sanitise(filepath.Base(repo))
	prevHome := boxUserHome
	boxUserHome = func(name string) (string, error) {
		if ext == ".plist" {
			return "/Users/" + name, nil
		}
		return "/var/lib/" + name, nil
	}
	t.Cleanup(func() { boxUserHome = prevHome })
	unit = filepath.Join(system, label+ext)
	if ext == ".plist" {
		writeUnit(t, unit, `<plist version="1.0"><dict><key>Label</key><string>x</string>`+
			`<key>UserName</key><string>_kiln-app</string>`+
			`<key>ProgramArguments</key><array><string>/usr/local/bin/kiln</string><string>watch</string></array>`+
			`<key>WorkingDirectory</key><string>`+repo+`</string>`+
			`<key>EnvironmentVariables</key><dict><key>PATH</key><string>`+unitPATH+`</string>`+
			`<key>DOCKER_HOST</key><string>`+oldSocket+`</string>`+
			`<key>`+containerguard.RecordVar+`</key><string>`+oldSocket+`</string></dict></dict></plist>`)
	} else {
		writeUnit(t, unit, "[Unit]\nDescription=kiln\n\n[Service]\nType=oneshot\nUser=_kiln-app\nWorkingDirectory="+repo+
			"\n"+systemdEnvironment("PATH", unitPATH)+"\n"+systemdEnvironment("DOCKER_HOST", oldSocket)+
			"\n"+systemdEnvironment(containerguard.RecordVar, oldSocket)+"\nExecStart=/usr/local/bin/kiln watch --once\n")
	}
	return repo, unit, label
}

// M2: `kiln box repin` changes, for a box that runs as its own user, only
// its engine: it prints the root steps that set DOCKER_HOST and the record
// in the box's system unit and restart it under the box's lock, and runs
// none of them.
func TestRepinPrintsTheStepsForTheEngineOnly(t *testing.T) {
	operatorHome(t)
	calls := recordingStubs(t)
	repo, unit, label := daemonBox(t, ".plist")
	before, _ := os.ReadFile(unit)

	out, _, code := capture(t, "box", "repin", "--docker-host", boxSocket, "--dir", repo)
	if code != ExitOK {
		t.Fatalf("code %d:\n%s", code, out)
	}
	if raw, err := os.ReadFile(calls); err == nil {
		t.Fatalf("repin ran tools:\n%s", raw)
	}
	if after, _ := os.ReadFile(unit); string(after) != string(before) {
		t.Error("repin changed the unit itself")
	}
	for _, want := range []string{
		"sudo /usr/bin/plutil -replace EnvironmentVariables.DOCKER_HOST -string " + sq(boxSocket) + " " + sq(unit),
		"sudo /usr/bin/plutil -replace EnvironmentVariables." + containerguard.RecordVar + " -string " + sq(boxSocket) + " " + sq(unit),
		"sudo /usr/bin/plutil -lint " + sq(unit),
		"sudo /bin/launchctl bootout system/" + label,
		"sudo /bin/launchctl bootstrap system " + sq(unit),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("repin does not print %q:\n%s", want, out)
		}
	}
	for _, other := range []string{"KILN_TRUSTED_KEYS", "PATH", "UserName", "ProgramArguments"} {
		if strings.Contains(out, "EnvironmentVariables."+other) || strings.Contains(out, ":"+other) {
			t.Errorf("repin touches %s:\n%s", other, out)
		}
	}
}

// On Linux the steps are a drop-in for the box's service that sets the two
// values, and a daemon-reload; the next tick reads them.
func TestRepinOnLinuxWritesADropInForTheEngineOnly(t *testing.T) {
	operatorHome(t)
	recordingStubs(t)
	repo, unit, label := daemonBox(t, ".service")
	out, _, code := capture(t, "box", "repin", "--docker-host", "unix:///var/lib/_kiln-app/.colima/default/docker.sock", "--dir", repo)
	if code != ExitOK {
		t.Fatalf("code %d:\n%s", code, out)
	}
	dropIn := unit + ".d/kiln-docker.conf"
	for _, want := range []string{
		"sudo /bin/mkdir -p -m 755 " + sq(unit+".d"),
		`Environment="DOCKER_HOST=unix:///var/lib/_kiln-app/.colima/default/docker.sock"`,
		`Environment="` + containerguard.RecordVar + `=unix:///var/lib/_kiln-app/.colima/default/docker.sock"`,
		sq(dropIn),
		"sudo /bin/systemctl daemon-reload",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("repin does not print %q:\n%s", want, out)
		}
	}
	_ = label
}

// none removes the engine: DOCKER_HOST goes, the record says none.
func TestRepinToNoEngine(t *testing.T) {
	operatorHome(t)
	recordingStubs(t)
	repo, unit, _ := daemonBox(t, ".plist")
	out, _, code := capture(t, "box", "repin", "--docker-host", "none", "--dir", repo)
	if code != ExitOK {
		t.Fatalf("code %d:\n%s", code, out)
	}
	for _, want := range []string{
		"sudo /usr/bin/plutil -replace EnvironmentVariables.DOCKER_HOST -string '' " + sq(unit),
		"sudo /usr/bin/plutil -replace EnvironmentVariables." + containerguard.RecordVar + " -string " + sq(containerguard.NoEngine) + " " + sq(unit),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("repin does not print %q:\n%s", want, out)
		}
	}
}

// repin is for a box that runs as its own user, with an engine that box
// user owns; anything else is refused before a step is printed.
func TestRepinRefuses(t *testing.T) {
	operatorHome(t)
	recordingStubs(t)
	repo, _, _ := daemonBox(t, ".plist")
	for name, args := range map[string][]string{
		"no engine named":        {"box", "repin", "--dir", repo},
		"another user's home":    {"box", "repin", "--docker-host", "unix:///Users/_kiln-other/x.sock", "--dir", repo},
		"not a unix socket":      {"box", "repin", "--docker-host", "tcp://1.2.3.4:2375", "--dir", repo},
		"a box that runs as you": {"box", "repin", "--docker-host", boxSocket, "--dir", t.TempDir()},
	} {
		t.Run(name, func(t *testing.T) {
			out, _, code := capture(t, args...)
			if code == ExitOK || strings.Contains(out, "sudo ") {
				t.Errorf("code %d, printed:\n%s", code, out)
			}
		})
	}
}

// A box that runs as you has no system unit: repin says it is for a box
// that runs as its own user.
func TestRepinSaysItIsForABoxUser(t *testing.T) {
	operatorHome(t)
	recordingStubs(t)
	daemonBox(t, ".plist")
	out, errOut, code := capture(t, "box", "repin", "--docker-host", boxSocket, "--dir", t.TempDir())
	if code == ExitOK || !strings.Contains(out+errOut, "repin is for a box that runs as its own user") {
		t.Errorf("code %d:\n%s%s", code, out, errOut)
	}
}

// rootCommands are the commands of out that run as root: each sudo that
// does not run as another user, up to the next pipe, ; or &&.
func rootCommands(out string) []string {
	var cmds []string
	for line := range strings.SplitSeq(out, "\n") {
		for _, part := range strings.SplitAfter(line, "sudo ")[1:] {
			if strings.HasPrefix(part, "-u ") || strings.HasPrefix(part, "-H -u ") {
				continue
			}
			end := len(part)
			for _, sep := range []string{" | ", "; ", " && ", ")"} {
				if i := strings.Index(part, sep); i >= 0 && i < end {
					end = i
				}
			}
			cmds = append(cmds, part[:end])
		}
	}
	return cmds
}

// vee kiln-m2, 3: root never opens a path below the checkout or the box
// user's home, where the box user could put a link; only the unit, and
// values written into it, may name them. The lock a tick takes is taken
// as the box user.
func TestRepinsRootCommandsNameNoPathTheBoxUserControls(t *testing.T) {
	for _, ext := range []string{".plist", ".service"} {
		t.Run(ext, func(t *testing.T) {
			operatorHome(t)
			recordingStubs(t)
			repo, unit, _ := daemonBox(t, ext)
			socket := boxSocket
			if ext == ".service" {
				socket = "unix:///var/lib/_kiln-app/.colima/default/docker.sock"
			}
			home := strings.TrimSuffix(strings.TrimPrefix(socket, "unix://"), "/.colima/default/docker.sock")
			out, _, code := capture(t, "box", "repin", "--docker-host", socket, "--dir", repo)
			if code != ExitOK {
				t.Fatalf("code %d:\n%s", code, out)
			}
			cmds := rootCommands(out)
			if len(cmds) == 0 {
				t.Fatalf("no root command:\n%s", out)
			}
			for _, c := range cmds {
				c = strings.ReplaceAll(c, sq(socket), "")
				c = strings.ReplaceAll(c, sq(oldSocket), "")
				if strings.Contains(c, repo) || strings.Contains(c, home) {
					t.Errorf("root runs %q, which names a path the box user controls:\n%s", c, out)
				}
				_ = unit
			}
			if ext == ".plist" {
				lock := "sudo -u _kiln-app /usr/bin/lockf -k -t 1800 " + sq(filepath.Join(repo, ".kiln", "lock"))
				if !strings.Contains(out, lock) {
					t.Errorf("the tick's lock is not taken as the box user (%q):\n%s", lock, out)
				}
				// Root restarts the box only once the lock holder says it holds it.
				if !strings.Contains(out, "{ read -r held && { sudo /bin/launchctl bootout") {
					t.Errorf("the restart does not wait for the lock:\n%s", out)
				}
			}
		})
	}
}

// vee kiln-m2, 4: containers a box left on its old engine keep their
// mounts, and after a repin nothing checks that engine. The first step
// lists them, as the box user, and says the list must be empty.
func TestRepinFirstListsWhatStillRunsOnTheOldEngine(t *testing.T) {
	for name, to := range map[string]string{"another engine": boxSocket, "none": "none"} {
		t.Run(name, func(t *testing.T) {
			operatorHome(t)
			recordingStubs(t)
			repo, _, _ := daemonBox(t, ".plist")
			out, _, code := capture(t, "box", "repin", "--docker-host", to, "--dir", repo)
			if code != ExitOK {
				t.Fatalf("code %d:\n%s", code, out)
			}
			ps := "sudo -H -u _kiln-app /usr/bin/env PATH=" + sq(unitPATH) + " DOCKER_HOST=" + sq(oldSocket) + " docker ps"
			i, j := strings.Index(out, ps), strings.Index(out, "plutil")
			if i < 0 || j < 0 || i > j {
				t.Errorf("no listing of the old engine (%q) before the unit changes:\n%s", ps, out)
			}
			if !strings.Contains(out, "must list no container") {
				t.Errorf("does not say the list must be empty:\n%s", out)
			}
		})
	}
}

// After bootout a failing bootstrap leaves the box off: the steps say how
// the owner sees that and what to run.
func TestRepinSaysHowToSeeTheBoxIsOff(t *testing.T) {
	operatorHome(t)
	recordingStubs(t)
	repo, unit, label := daemonBox(t, ".plist")
	out, _, _ := capture(t, "box", "repin", "--docker-host", boxSocket, "--dir", repo)
	for _, want := range []string{
		"sudo /bin/launchctl print system/" + label,
		"sudo /usr/bin/plutil -lint " + sq(unit),
	} {
		if i := strings.LastIndex(out, want); i < strings.Index(out, "bootstrap system") {
			t.Errorf("after the bootstrap, no %q:\n%s", want, out)
		}
	}
}

// vee kiln-m2, 2: a unit is chosen by its label, which two checkouts of
// the same name share: repin refuses a unit of another checkout and names
// both.
func TestRepinRefusesTheUnitOfAnotherCheckout(t *testing.T) {
	operatorHome(t)
	recordingStubs(t)
	repo, _, _ := daemonBox(t, ".plist")
	other := filepath.Join(t.TempDir(), filepath.Base(repo))
	if err := os.MkdirAll(other, 0o750); err != nil {
		t.Fatal(err)
	}
	out, errOut, code := capture(t, "box", "repin", "--docker-host", boxSocket, "--dir", other)
	if code == ExitOK || strings.Contains(out, "sudo ") {
		t.Fatalf("code %d, printed:\n%s", code, out)
	}
	if !strings.Contains(out+errOut, repo) || !strings.Contains(out+errOut, other) {
		t.Errorf("the refusal does not name both checkouts:\n%s%s", out, errOut)
	}
}

// A unit with no DOCKER_HOST reaches the default socket: that is the old
// engine to list. A unit that recorded no engine has nothing to list.
func TestRepinListsTheDefaultSocketOrNothing(t *testing.T) {
	for name, c := range map[string]struct{ env, want string }{
		"no DOCKER_HOST": {env: "", want: "DOCKER_HOST=" + sq(containerguard.DefaultHost) + " docker ps"},
		"no engine":      {env: `<key>` + containerguard.RecordVar + `</key><string>none</string>`, want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			operatorHome(t)
			recordingStubs(t)
			repo, unit, _ := daemonBox(t, ".plist")
			writeUnit(t, unit, `<plist version="1.0"><dict><key>Label</key><string>x</string>`+
				`<key>UserName</key><string>_kiln-app</string>`+
				`<key>WorkingDirectory</key><string>`+repo+`</string>`+
				`<key>EnvironmentVariables</key><dict><key>PATH</key><string>`+unitPATH+`</string>`+c.env+`</dict></dict></plist>`)
			out, _, code := capture(t, "box", "repin", "--docker-host", boxSocket, "--dir", repo)
			if code != ExitOK {
				t.Fatalf("code %d:\n%s", code, out)
			}
			switch {
			case c.want != "" && !strings.Contains(out, c.want):
				t.Errorf("does not list %q:\n%s", c.want, out)
			case c.want == "" && strings.Contains(out, "docker ps"):
				t.Errorf("lists an engine the box never had:\n%s", out)
			}
		})
	}
}
