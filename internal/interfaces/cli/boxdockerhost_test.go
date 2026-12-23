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
		writeUnit(t, unit, daemonPlist(repo, "_kiln-app", "/usr/bin"))
	} else {
		writeUnit(t, unit, "[Unit]\nDescription=kiln\n\n[Service]\nType=oneshot\nUser=_kiln-app\nWorkingDirectory="+repo+"\nExecStart=/usr/local/bin/kiln watch --once\n")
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
		"sudo /usr/bin/lockf -k -t 1800 " + sq(filepath.Join(repo, ".kiln", "lock")) + " /bin/launchctl bootout system/" + label,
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
		"sudo /usr/bin/plutil -remove EnvironmentVariables.DOCKER_HOST " + sq(unit),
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
