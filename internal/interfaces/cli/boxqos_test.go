package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A box's gate runs at the default QoS (#212): with ProcessType Background,
// everything the gate starts is confined to efficiency cores, I/O-throttled
// and timer-coalesced, and wall-clock-bounded tests (netrun's 5 s git bound)
// fail below the oversubscription mark. Both units kiln writes on macOS,
// the operator's agent and the box user's daemon, ask for Standard.
func TestABoxUnitRunsItsGatesAtTheDefaultQoS(t *testing.T) {
	home := operatorHome(t)
	agent := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "app"), baseEnv(home), false, 5*time.Minute)
	for name, unit := range map[string]string{"agent": agent.plist(), "daemon": testPlan(t, "darwin", home).unit()} {
		if !strings.Contains(unit, "<key>ProcessType</key><string>Standard</string>") {
			t.Errorf("%s: the unit does not ask for the default QoS:\n%s", name, unit)
		}
		if strings.Contains(unit, "Background") {
			t.Errorf("%s: the unit still runs the box at Background QoS", name)
		}
	}
}

// A box installed before #212 still says Background: doctor names it, and
// the reinstall that fixes it.
func TestDoctorNamesABoxThatRunsItsGatesAtBackgroundQoS(t *testing.T) {
	h := boxHost{home: operatorHome(t), user: "op", goos: "darwin", systemDirs: []string{t.TempDir()}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(map[string]int{"op": 501})}
	old := strings.Replace(daemonPlist("/srv/old", "", "/usr/bin"), "</dict></plist>", "<key>ProcessType</key><string>Background</string></dict></plist>", 1)
	writeUnit(t, filepath.Join(h.home, "Library", "LaunchAgents", boxLabelPrefix+"old.plist"), old)
	writeUnit(t, filepath.Join(h.home, "Library", "LaunchAgents", boxLabelPrefix+"new.plist"),
		strings.Replace(old, "Background", "Standard", 1))
	var r doctorReport
	r.checkBoxQoS(h)
	out := r.String()
	if line := lineOf(out, "box old:"); !reportHas(out, "warn", "box old:") || !strings.Contains(line, "#212") || !strings.Contains(line, "kiln box install") {
		t.Errorf("doctor does not name box old's Background QoS and the fix:\n%s", out)
	}
	if strings.Contains(out, "box new:") && !reportHas(out, "ok", "box new:") {
		t.Errorf("box new, at Standard, is warned about:\n%s", out)
	}
}
