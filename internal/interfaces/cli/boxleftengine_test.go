package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
)

// askedEngines stands in the container guard for an engine a box leaves:
// it records each engine and checkout it is asked about and answers err.
func askedEngines(t *testing.T, err error) *[]string {
	t.Helper()
	var asked []string
	was := leftEngineClean
	leftEngineClean = func(_ context.Context, e containerguard.Engine, repo string) error {
		asked = append(asked, fmt.Sprintf("%s %s declared=%v", e.Host, repo, e.Declared))
		return err
	}
	t.Cleanup(func() { leftEngineClean = was })
	return &asked
}

// agentWithUnit is an agent whose installed unit holds env.
func agentWithUnit(t *testing.T, env map[string]string) *agent {
	t.Helper()
	dir := t.TempDir()
	vars := ""
	for k, v := range env {
		vars += "<key>" + k + "</key><string>" + v + "</string>"
	}
	unit := filepath.Join(dir, "de.klarlabs.kiln.app.plist")
	writeUnit(t, unit, `<plist version="1.0"><dict><key>Label</key><string>x</string>`+
		`<key>WorkingDirectory</key><string>/srv/app</string>`+
		`<key>EnvironmentVariables</key><dict>`+vars+`</dict></dict></plist>`)
	return &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln", env: carriedEnv(), unit: unit}
}

const (
	leftColima = "unix:///Users/me/.colima/old/docker.sock"
	newColima  = "unix:///Users/me/.colima/default/docker.sock"
)

// A reinstall that pins another engine first asks the engine the unit
// pinned so far, with the same guard a trusted run asks: once the unit
// names another, nothing checks it, and a container left there that can
// write the box's files keeps doing so. It refuses while one runs.
func TestAReinstallChecksTheEngineTheBoxLeaves(t *testing.T) {
	stubDocker(t, newColima, nil)
	asked := askedEngines(t, fmt.Errorf("%w: c0ffee mounts the clone", ports.ErrContainerRunning))
	a := agentWithUnit(t, map[string]string{"DOCKER_HOST": leftColima, containerguard.RecordVar: leftColima})
	err := a.pinDocker(t.Context())
	if err == nil || !errors.Is(err, ports.ErrContainerRunning) || !strings.Contains(err.Error(), leftColima) {
		t.Fatalf("pinDocker = %v, want a refusal naming %s", err, leftColima)
	}
	if want := leftColima + " /srv/app declared=true"; len(*asked) != 1 || (*asked)[0] != want {
		t.Errorf("asked %q, want %q", *asked, want)
	}
}

// The same engine again, a box that recorded none, or no unit yet: nothing
// is left behind, and nothing is asked.
func TestAReinstallOnTheSameEngineAsksNothing(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"the same engine": {"DOCKER_HOST": newColima, containerguard.RecordVar: newColima},
		"no engine":       {containerguard.RecordVar: containerguard.NoEngine},
	} {
		t.Run(name, func(t *testing.T) {
			stubDocker(t, newColima, nil)
			asked := askedEngines(t, errors.New("asked"))
			if err := agentWithUnit(t, env).pinDocker(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(*asked) != 0 {
				t.Errorf("asked %q", *asked)
			}
		})
	}
	t.Run("no unit yet", func(t *testing.T) {
		stubDocker(t, newColima, nil)
		asked := askedEngines(t, errors.New("asked"))
		a := &agent{repo: "/srv/app", every: 5 * time.Minute, exe: "/bin/kiln", env: carriedEnv(),
			unit: filepath.Join(t.TempDir(), "none.plist")}
		if err := a.pinDocker(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(*asked) != 0 {
			t.Errorf("asked %q", *asked)
		}
	})
}

// A unit from before the pin (no record, DOCKER_HOST empty) reached the
// installing shell's current context, which is what docker resolves now:
// that is the engine it leaves.
func TestAUnitFromBeforeThePinLeavesTheShellsEngine(t *testing.T) {
	desktop := "unix:///Users/me/.docker/run/docker.sock"
	stubDocker(t, desktop, nil)
	asked := askedEngines(t, nil)
	a := agentWithUnit(t, map[string]string{"PATH": "/usr/bin"})
	a.env["DOCKER_HOST"] = ""
	// The move pins the box user's own engine: the box leaves the shell's.
	if err := checkLeftEngine(t.Context(), a.unitEnv(t), map[string]string{"DOCKER_HOST": newColima,
		containerguard.RecordVar: newColima}, "/srv/app", false); err != nil {
		t.Fatal(err)
	}
	if want := desktop + " /srv/app declared=true"; len(*asked) != 1 || (*asked)[0] != want {
		t.Errorf("asked %q, want %q", *asked, want)
	}
}

// unitEnv is the environment of a's installed unit.
func (a *agent) unitEnv(t *testing.T) map[string]string {
	t.Helper()
	env, err := unitEnvironment(a.unit)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// The move to a box user leaves the operator's engine: the script is not
// written while a container there can write the box's files.
func TestTheMoveChecksTheEngineTheBoxLeaves(t *testing.T) {
	home := operatorHome(t)
	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
	stubDocker(t, leftColima, nil)
	asked := askedEngines(t, fmt.Errorf("%w: c0ffee mounts the clone", ports.ErrContainerRunning))
	env := baseEnv(home)
	env["DOCKER_HOST"], env[containerguard.RecordVar] = leftColima, leftColima
	repo := filepath.Join(home, "Developer", "boxes", "app")
	shell := installedAgent(t, "darwin", home, repo, env, false, 5*time.Minute)
	script := filepath.Join(t.TempDir(), "move.sh")
	o := boxUserOptions{User: "_kiln-app", Operator: "op", OperatorUID: 501, OperatorHome: home, BoxHome: "/Users/_kiln-app",
		DockerHost: boxSocket}
	err := shell.installAsUser(t.Context(), IO{Out: &strings.Builder{}, Err: &strings.Builder{}}, o, script)
	if err == nil || !strings.Contains(err.Error(), leftColima) {
		t.Fatalf("installAsUser = %v, want a refusal naming %s", err, leftColima)
	}
	if _, statErr := os.Stat(script); statErr == nil {
		t.Error("the script was written")
	}
	if len(*asked) != 1 || !strings.HasPrefix((*asked)[0], leftColima+" "+repo) {
		t.Errorf("asked %q", *asked)
	}
}

// shortSocketDir is a directory short enough for a unix socket's path.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// An engine gone for good (Docker Desktop removed, the VM deleted) can
// never be started to be checked: the refusal names the way out, a flag
// the operator sets by hand.
func TestTheRefusalNamesTheWayOutForAnEngineGoneForGood(t *testing.T) {
	stubDocker(t, newColima, nil)
	askedEngines(t, fmt.Errorf("%w: the engine does not answer", ports.ErrContainerRunning))
	a := agentWithUnit(t, map[string]string{"DOCKER_HOST": leftColima, containerguard.RecordVar: leftColima})
	if err := a.pinDocker(t.Context()); err == nil || !strings.Contains(err.Error(), "--left-engine-gone") {
		t.Fatalf("pinDocker = %v, want it to name --left-engine-gone", err)
	}
}

// --left-engine-gone skips the check of an engine whose socket answers
// nothing, and is refused while it still answers: an engine that answers
// is not gone, and can be checked.
func TestLeftEngineGone(t *testing.T) {
	dir := shortSocketDir(t)
	gone := "unix://" + filepath.Join(dir, "gone.sock")
	t.Run("nothing answers", func(t *testing.T) {
		stubDocker(t, newColima, nil)
		asked := askedEngines(t, errors.New("asked"))
		a := agentWithUnit(t, map[string]string{"DOCKER_HOST": gone, containerguard.RecordVar: gone})
		a.leftEngineGone = true
		if err := a.pinDocker(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(*asked) != 0 {
			t.Errorf("asked %q", *asked)
		}
	})
	t.Run("the socket answers", func(t *testing.T) {
		path := filepath.Join(dir, "up.sock")
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		stubDocker(t, newColima, nil)
		asked := askedEngines(t, nil)
		up := "unix://" + path
		a := agentWithUnit(t, map[string]string{"DOCKER_HOST": up, containerguard.RecordVar: up})
		a.leftEngineGone = true
		err = a.pinDocker(t.Context())
		if err == nil || !strings.Contains(err.Error(), "still answers") {
			t.Fatalf("pinDocker = %v, want a refusal: the engine still answers", err)
		}
		if len(*asked) != 0 {
			t.Errorf("asked %q", *asked)
		}
	})
	t.Run("the move takes it too", func(t *testing.T) {
		home := operatorHome(t)
		t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
		stubDocker(t, gone, nil)
		asked := askedEngines(t, errors.New("asked"))
		env := baseEnv(home)
		env["DOCKER_HOST"], env[containerguard.RecordVar] = gone, gone
		repo := filepath.Join(home, "Developer", "boxes", "app")
		shell := installedAgent(t, "darwin", home, repo, env, false, 5*time.Minute)
		o := boxUserOptions{User: "_kiln-app", Operator: "op", OperatorUID: 501, OperatorHome: home,
			BoxHome: "/Users/_kiln-app", DockerHost: boxSocket, LeftEngineGone: true}
		if err := shell.installAsUser(t.Context(), IO{Out: &strings.Builder{}, Err: &strings.Builder{}}, o,
			filepath.Join(t.TempDir(), "move.sh")); err != nil {
			t.Fatal(err)
		}
		if len(*asked) != 0 {
			t.Errorf("asked %q", *asked)
		}
	})
}

// `kiln box install --left-engine-gone` reaches the check: without it the
// box is refused and the refusal names it; with it, an engine nothing
// answers for is not asked.
func TestBoxInstallTakesLeftEngineGone(t *testing.T) {
	gone := "unix://" + filepath.Join(shortSocketDir(t), "gone.sock")
	for _, flag := range []bool{false, true} {
		t.Run(fmt.Sprint(flag), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			recordingStubs(t)
			stubDocker(t, newColima, nil)
			asked := askedEngines(t, fmt.Errorf("%w: the engine does not answer", ports.ErrContainerRunning))
			repo := gittest.New(t)
			repo.Commit("first", "a.txt", "a\n")
			a, err := newAgent(repo.Dir, 5*time.Minute, false)
			if err != nil {
				t.Fatal(err)
			}
			// The installed unit, as kiln wrote it, naming the gone engine: a
			// reinstall starts from it (#381).
			a.env["DOCKER_HOST"], a.env[containerguard.RecordVar] = gone, gone
			if strings.HasSuffix(a.unit, ".plist") {
				writeUnit(t, a.unit, a.plist())
			} else {
				writeUnit(t, a.servicePath(), a.service())
				writeUnit(t, a.unit, a.timer())
			}
			// The box moves: the installing shell names the new engine. Without
			// it a reinstall keeps the unit's (#381), and leaves nothing.
			t.Setenv("DOCKER_HOST", newColima)
			args := []string{"box", "install", "--dir", repo.Dir}
			if flag {
				args = append(args, "--left-engine-gone")
			}
			_, errOut, _ := capture(t, args...)
			switch {
			case !flag && (len(*asked) != 1 || !strings.Contains(errOut, "--left-engine-gone")):
				t.Errorf("asked %q, stderr %q: want the engine asked and the flag named", *asked, errOut)
			case flag && (len(*asked) != 0 || strings.Contains(errOut, "leaves the docker engine")):
				t.Errorf("asked %q, stderr %q: want no check", *asked, errOut)
			}
		})
	}
}

// On Linux the unit is a timer and the engine is in the service beside it:
// the left-engine check reads the service, so a box moving off an engine is
// asked about it there too (it read the timer, found nothing, and asked
// nothing).
func TestTheLeftEngineCheckReadsTheLinuxService(t *testing.T) {
	gone := "unix://" + filepath.Join(shortSocketDir(t), "gone.sock")
	stubDocker(t, newColima, nil)
	asked := askedEngines(t, fmt.Errorf("%w: the engine does not answer", ports.ErrContainerRunning))
	t.Setenv("DOCKER_HOST", newColima)
	a, err := newAgent(t.TempDir(), 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	a.goos, a.unit = "linux", filepath.Join(t.TempDir(), "de.klarlabs.kiln.app.timer")
	writeUnit(t, a.servicePath(), "[Service]\n"+systemdEnvironment("DOCKER_HOST", gone)+"\n"+
		systemdEnvironment(containerguard.RecordVar, gone)+"\n")
	writeUnit(t, a.unit, "[Timer]\nOnUnitActiveSec=300s\n")

	err = a.pinDocker(t.Context())
	if len(*asked) != 1 || err == nil || !strings.Contains(err.Error(), "--left-engine-gone") {
		t.Errorf("asked %q, err %v: want the old engine asked and the flag named", *asked, err)
	}
}
