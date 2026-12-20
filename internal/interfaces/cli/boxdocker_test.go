package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// stubDocker makes the installing shell's docker engine host, or err.
func stubDocker(t *testing.T, host string, err error) {
	t.Helper()
	was := resolveDocker
	resolveDocker = func(context.Context) (string, error) { return host, err }
	t.Cleanup(func() { resolveDocker = was })
}

// `kiln box install` resolves the engine once, from the installing shell,
// and writes it into the unit as DOCKER_HOST and the record boot checks it
// against: boot never reads a docker context, which the box user's runs
// can switch before they force a restart (#268 re-review).
func TestBoxInstallPinsTheDockerEngineInTheUnit(t *testing.T) {
	colima := "unix:///Users/me/.colima/default/docker.sock"
	t.Setenv("DOCKER_CONTEXT", "colima")
	for name, c := range map[string]struct {
		host     string
		wantHost string
		record   string
	}{
		"a context":   {colima, colima, colima},
		"the default": {containerguard.DefaultHost, containerguard.DefaultHost, containerguard.DefaultHost},
		"no docker":   {"", "", containerguard.NoEngine},
	} {
		t.Run(name, func(t *testing.T) {
			stubDocker(t, c.host, nil)
			a := &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln", env: carriedEnv()}
			if err := a.pinDocker(t.Context()); err != nil {
				t.Fatal(err)
			}
			if a.env["DOCKER_HOST"] != c.wantHost || a.env[containerguard.RecordVar] != c.record {
				t.Errorf("unit env DOCKER_HOST=%q %s=%q, want %q and %q", a.env["DOCKER_HOST"],
					containerguard.RecordVar, a.env[containerguard.RecordVar], c.wantHost, c.record)
			}
			if _, ok := a.env["DOCKER_CONTEXT"]; ok {
				t.Error("the unit still names a docker context")
			}
			if c.wantHost == "" {
				if _, ok := a.env["DOCKER_HOST"]; ok {
					t.Error("no engine, and the unit sets DOCKER_HOST")
				}
			}
			for _, unit := range []string{a.plist(), a.service()} {
				if !strings.Contains(unit, containerguard.RecordVar) {
					t.Errorf("the unit lacks %s:\n%s", containerguard.RecordVar, unit)
				}
			}
			// What boot then reads, from the unit alone.
			got := containerguard.Pinned(func(k string) string { return a.env[k] })
			if got.Unresolved != "" || got.Host != c.wantHost {
				t.Errorf("boot reads %+v from the unit, want %q", got, c.wantHost)
			}
		})
	}
}

// A context kiln cannot read at install refuses the install, saying to set
// DOCKER_HOST: never a box with no engine pinned.
func TestBoxInstallRefusesAnEngineItCannotResolve(t *testing.T) {
	stubDocker(t, "", errors.New("docker context inspect: exit 1: context \"gone\" does not exist"))
	a := &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln", env: carriedEnv()}
	if err := a.pinDocker(t.Context()); err == nil || !strings.Contains(err.Error(), "DOCKER_HOST") {
		t.Errorf("pinDocker = %v, want a refusal naming DOCKER_HOST", err)
	}
}

// The box user's unit, which root owns, records the box user's engine: its
// DOCKER_HOST, the default socket the script checks for, or none with
// --without-docker. The operator's record never carries over.
func TestBoxUserUnitRecordsTheBoxUsersEngine(t *testing.T) {
	home := operatorHome(t)
	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
	colima := "unix:///Users/_kiln/.colima/default/docker.sock"
	for name, c := range map[string]struct {
		env           map[string]string
		withoutDocker bool
		host, record  string
	}{
		"its own engine": {map[string]string{"DOCKER_HOST": colima, containerguard.RecordVar: colima}, false, colima, colima},
		"the operator's": {map[string]string{"DOCKER_HOST": "unix://" + filepath.Join(home, ".docker", "run", "docker.sock"),
			containerguard.RecordVar: "unix://" + filepath.Join(home, ".docker", "run", "docker.sock"), "DOCKER_CONTEXT": "desktop-linux"},
			false, containerguard.DefaultHost, containerguard.DefaultHost},
		"without docker": {map[string]string{"DOCKER_HOST": colima}, true, "", containerguard.NoEngine},
	} {
		t.Run(name, func(t *testing.T) {
			env := baseEnv(home)
			for k, v := range c.env {
				env[k] = v
			}
			shell := installedAgent(t, "darwin", home, filepath.Join(home, "app-"+strings.ReplaceAll(name, " ", "-")), env, false, 5*time.Minute)
			p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home,
				WithoutDocker: c.withoutDocker})
			if err != nil {
				t.Fatal(err)
			}
			got := p.daemon.env
			if got["DOCKER_HOST"] != c.host || got[containerguard.RecordVar] != c.record {
				t.Errorf("box user's unit DOCKER_HOST=%q %s=%q, want %q and %q", got["DOCKER_HOST"],
					containerguard.RecordVar, got[containerguard.RecordVar], c.host, c.record)
			}
			if _, ok := got["DOCKER_CONTEXT"]; ok {
				t.Error("the box user's unit names a docker context")
			}
			if e := containerguard.Pinned(func(k string) string { return got[k] }); e.Unresolved != "" {
				t.Errorf("boot of the box user's unit: %s", e.Unresolved)
			}
		})
	}
}

// The re-review's reproduction: a box installed while the current context
// was its own engine; a run then switches currentContext to default (or
// removes the config) and forces a restart. The next boot still asks the
// engine install pinned, which is down, and refuses; it never re-pins the
// default socket, which on a colima Mac does not exist and would read as
// no engine. Needs the docker CLI (contexts only; no engine is asked).
func TestAContextSwitchedBetweenBootsDoesNotMoveTheEngine(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker CLI")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", containerguard.RecordVar} {
		t.Setenv(k, "")
	}
	// No engine there, and short enough for a unix socket path.
	sock := "unix:///nonexistent/kiln-test/docker.sock"
	docker := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	docker("context", "create", "boxengine", "--docker", "host="+sock)
	docker("context", "use", "boxengine")

	a := &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln", env: carriedEnv()}
	if err := a.pinDocker(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a.env["DOCKER_HOST"] != sock {
		t.Fatalf("install pinned %q, want the current context's %q", a.env["DOCKER_HOST"], sock)
	}
	// The unit's environment is what boot gets.
	a.env["KILN_TICK_EVERY"] = "5m0s"
	for k, v := range a.env {
		t.Setenv(k, v)
	}
	repo := t.TempDir()
	boot := func() error {
		t.Helper()
		g := &containerguard.Guard{Runner: execx.NewSystem(), Engine: containerguard.Pinned(os.Getenv)}
		if g.Engine.Host != sock || !g.Engine.Declared {
			t.Errorf("boot pinned %+v, want the installed %s, declared", g.Engine, sock)
		}
		return g.Clean(t.Context(), repo)
	}
	if err := boot(); !errors.Is(err, ports.ErrContainerRunning) {
		t.Fatalf("first boot, the box's engine down: Clean = %v, want a refusal", err)
	}

	// The run's switch, then a restart.
	docker("context", "use", "default")
	if err := boot(); !errors.Is(err, ports.ErrContainerRunning) {
		t.Errorf("after the context was switched to default: Clean = %v, want a refusal", err)
	}
	if err := os.RemoveAll(filepath.Join(home, ".docker")); err != nil {
		t.Fatal(err)
	}
	if err := boot(); !errors.Is(err, ports.ErrContainerRunning) {
		t.Errorf("after the docker configuration was removed: Clean = %v, want a refusal", err)
	}
}

// A unit `kiln box install` wrote before the engine was recorded refuses
// trusted runs until the box is installed again: boot will not resolve a
// context for it.
func TestAnOlderUnitWithoutARecordRefuses(t *testing.T) {
	t.Setenv("KILN_TICK_EVERY", "5m0s")
	t.Setenv("DOCKER_HOST", "")
	t.Setenv(containerguard.RecordVar, "")
	g := &containerguard.Guard{Runner: execx.NewSystem(), Engine: containerguard.Pinned(os.Getenv)}
	err := g.Clean(t.Context(), t.TempDir())
	if !errors.Is(err, ports.ErrContainerRunning) || !strings.Contains(err.Error(), "kiln box install again") {
		t.Errorf("Clean = %v, want a refusal asking to install the box again", err)
	}
}

// `kiln box install` pins the engine before it writes or loads anything:
// one it cannot resolve leaves no unit behind.
func TestBoxInstallResolvesTheEngineFirst(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	calls := recordingStubs(t)
	stubDocker(t, "", errors.New("docker context inspect: exit 1: context \"gone\" does not exist"))
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")

	_, errOut, code := capture(t, "box", "install", "--dir", repo.Dir)
	if code != ExitConfig || !strings.Contains(errOut, "DOCKER_HOST") {
		t.Fatalf("code %d, stderr %q: want a configuration refusal naming DOCKER_HOST", code, errOut)
	}
	if raw, err := os.ReadFile(calls); err == nil {
		t.Errorf("install went on to run tools:\n%s", raw)
	}
	for _, dir := range []string{filepath.Join(home, "Library", "LaunchAgents"), filepath.Join(home, ".config", "systemd")} {
		if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
			t.Errorf("install wrote %s: %v", dir, entries)
		}
	}
}
