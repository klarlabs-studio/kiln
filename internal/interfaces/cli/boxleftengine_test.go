package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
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
		containerguard.RecordVar: newColima}, "/srv/app"); err != nil {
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
