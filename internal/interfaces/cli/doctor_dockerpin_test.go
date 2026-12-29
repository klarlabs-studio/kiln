package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
)

// Since #268 a box unit without the docker engine kiln box install pinned
// (KILN_DOCKER_ENGINE), or whose DOCKER_HOST is not that engine, refuses
// every trusted run. Doctor says so before an upgrade does it silently
// (#270), naming the box and the reinstall; a pinned box is reported fine.
func TestDoctorReportsAMissingOrMismatchedDockerEnginePin(t *testing.T) {
	h, home := gitGuardHost(t)
	agents := filepath.Join(home, "Library", "LaunchAgents")
	colima := "unix:///Users/op/.colima/default/docker.sock"
	rec := containerguard.RecordVar
	for name, env := range map[string]map[string]string{
		"pinned":   {"DOCKER_HOST": colima, rec: colima},
		"nodocker": {rec: containerguard.NoEngine},
		"older":    {"DOCKER_HOST": colima},
		"moved":    {"DOCKER_HOST": containerguard.DefaultHost, rec: colima},
		"dropped":  {rec: colima},
		"added":    {"DOCKER_HOST": colima, rec: containerguard.NoEngine},
	} {
		writeUnit(t, filepath.Join(agents, boxLabelPrefix+name+".plist"), unitWithEnv("/srv/"+name, "", env))
	}
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"user.plist"),
		unitWithEnv("/Users/_kiln/boxes/user", "_kiln", nil))

	var r doctorReport
	r.checkDockerPins(h)
	out := r.String()

	for _, box := range []string{"older", "moved", "dropped", "added", "user"} {
		if !reportHas(out, "warn", "box "+box+":") {
			t.Errorf("doctor does not warn about box %s:\n%s", box, out)
		}
	}
	if !reportHas(out, "warn", "box older:") || !strings.Contains(lineOf(out, "box older:"), "kiln box install") {
		t.Errorf("the warning about an unpinned box does not say to reinstall it:\n%s", out)
	}
	// Each names its box's directory, or it reinstalls the box of the
	// checkout it is run in (#425).
	if line := lineOf(out, "box older:"); !strings.Contains(line, "kiln box install --dir /srv/older") {
		t.Errorf("the reinstall for box older names no directory: %q", line)
	}
	if line := lineOf(out, "box user:"); !strings.Contains(line, "kiln box install --user _kiln --dir /Users/_kiln/boxes/user") {
		t.Errorf("the reinstall for box user names no directory: %q", line)
	}
	if !strings.Contains(lineOf(out, "box user:"), "--user _kiln") {
		t.Errorf("the warning about a box with its own user does not name the reinstall with --user:\n%s", out)
	}
	for _, box := range []string{"pinned", "nodocker"} {
		if reportHas(out, "warn", "box "+box+":") {
			t.Errorf("doctor warns about box %s, which is pinned:\n%s", box, out)
		}
		if !reportHas(out, "ok", "box "+box+":") {
			t.Errorf("doctor does not report box %s's pin:\n%s", box, out)
		}
	}
}

func lineOf(out, want string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, want) {
			return line
		}
	}
	return ""
}

// `kiln doctor` runs the check: an installed box without the pin is named.
func TestDoctorChecksTheInstalledBoxesDockerPins(t *testing.T) {
	repoWith(t, publishingPipeline)
	home := operatorHome(t)
	writeUnit(t, filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"older.plist"),
		unitWithEnv("/srv/older", "", map[string]string{"KILN_TICK_EVERY": "5m0s"}))

	out, _, _ := capture(t, "doctor")
	if !reportHas(out, "warn", "box older:") || !strings.Contains(out, containerguard.RecordVar) {
		t.Errorf("doctor does not name the box without a docker engine pin:\n%s", out)
	}
}
