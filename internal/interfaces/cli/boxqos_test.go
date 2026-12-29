package cli

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Both units kiln writes on macOS, the operator's agent and the box user's
// daemon, ask for Standard, not Background (#212). Standard does not give a
// gate the default QoS, as #212 assumed: launchd holds everything the job
// starts at utility, and a child can't leave it; only Interactive gives
// default (#349, measured on macOS 27). Which one a box asks for is the
// operator's choice; until it changes, the units keep Standard and doctor
// says what it costs.
func TestEachBoxUnitAsksForStandard(t *testing.T) {
	home := operatorHome(t)
	agent := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "app"), baseEnv(home), false, 5*time.Minute)
	for name, unit := range map[string]string{"agent": agent.plist(), "daemon": testPlan(t, "darwin", home).unit()} {
		if !strings.Contains(unit, "<key>ProcessType</key><string>Standard</string>") {
			t.Errorf("%s: the unit does not ask for Standard:\n%s", name, unit)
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
	if line := lineOf(out, "box old:"); strings.Contains(line, "--user") {
		t.Errorf("an operator's box reinstalls as the operator's, got %q", line)
	}
	// Its own directory: a plain install rewrites the box of whichever
	// checkout doctor runs in, not the one it warns about (#425).
	if line := lineOf(out, "box old:"); !strings.Contains(line, "kiln box install --dir /srv/old") {
		t.Errorf("the fix names no directory, so it reinstalls another box when run elsewhere: %q", line)
	}
	if line := lineOf(out, "box new:"); strings.Contains(line, "#212") {
		t.Errorf("box new, at Standard, is named as Background:\n%s", out)
	}
}

// The QoS is the unit's own ProcessType, in the plist's top-level dict. An
// environment variable of that name, which a box may carry (#299 review),
// sits earlier in the file, inside EnvironmentVariables, and is not read
// as the unit's.
func TestDoctorReadsTheUnitsOwnProcessTypeNotAnEnvironmentVariable(t *testing.T) {
	withEnv := func(env, own string) string {
		return `<plist version="1.0"><dict><key>Label</key><string>x</string>` +
			`<key>EnvironmentVariables</key><dict><key>ProcessType</key><string>` + env + `</string></dict>` +
			`<key>ProcessType</key><string>` + own + `</string></dict></plist>`
	}
	h := boxHost{home: operatorHome(t), user: "op", goos: "darwin", systemDirs: []string{t.TempDir()}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(map[string]int{"op": 501})}
	dir := filepath.Join(h.home, "Library", "LaunchAgents")
	writeUnit(t, filepath.Join(dir, boxLabelPrefix+"slow.plist"), withEnv("Standard", "Background"))
	writeUnit(t, filepath.Join(dir, boxLabelPrefix+"fine.plist"), withEnv("Background", "Standard"))
	// Not a string: not a ProcessType launchd reads, so the default.
	writeUnit(t, filepath.Join(dir, boxLabelPrefix+"odd.plist"),
		strings.Replace(withEnv("Background", "x"), "<key>ProcessType</key><string>x</string>", "<key>ProcessType</key><integer>1</integer>", 1))

	var r doctorReport
	r.checkBoxQoS(h)
	out := r.String()

	if !reportHas(out, "warn", "box slow:") {
		t.Errorf("box slow runs at Background, its env var says Standard: not warned\n%s", out)
	}
	if line := lineOf(out, "box fine:"); !strings.Contains(line, "utility") || strings.Contains(line, "#212") {
		t.Errorf("box fine runs at Standard, its env var says Background: read as Background\n%s", out)
	}
	if line := lineOf(out, "box odd:"); !strings.Contains(line, "ProcessType Standard") {
		t.Errorf("box odd's ProcessType is no string, so the default: %q\n%s", line, out)
	}
}

// A box that runs as its own user is a daemon in the system domain
// (/Library/LaunchDaemons): doctor checks its QoS too.
func TestDoctorNamesABoxUserDaemonAtBackgroundQoS(t *testing.T) {
	system := t.TempDir()
	h := boxHost{home: operatorHome(t), user: "op", goos: "darwin", systemDirs: []string{system}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(map[string]int{"op": 501, "_kiln-own": 300})}
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"own.plist"), strings.Replace(daemonPlist("/srv/own", "_kiln-own", "/usr/bin"),
		"</dict></plist>", "<key>ProcessType</key><string>Background</string></dict></plist>", 1))

	var r doctorReport
	r.checkBoxQoS(h)
	out := r.String()

	if !reportHas(out, "warn", "box own:") || !strings.Contains(lineOf(out, "box own:"), "#212") {
		t.Errorf("doctor does not name the daemon box at Background QoS:\n%s", out)
	}
	// A daemon box runs as its own user: the fix installs it again as that
	// user, not as a LaunchAgent of the operator's.
	if line := lineOf(out, "box own:"); !strings.Contains(line, "kiln box install --user _kiln-own") {
		t.Errorf("the daemon box's fix should be kiln box install --user _kiln-own, got %q", line)
	}
}

// `kiln doctor` itself runs the QoS check, not only the function.
func TestDoctorReportsTheBoxQoS(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("launchd's QoS is macOS's")
	}
	repoWith(t, "")
	home := operatorHome(t)
	writeUnit(t, filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"old.plist"),
		strings.Replace(daemonPlist("/srv/old", "", "/usr/bin"), "</dict></plist>",
			"<key>ProcessType</key><string>Background</string></dict></plist>", 1))

	out, _, _ := capture(t, "doctor")

	if !strings.Contains(out, "box QoS") || !reportHas(out, "warn", "box old:") {
		t.Errorf("doctor's output has no QoS check for box old:\n%s", out)
	}
}

// doctor names the QoS a box's gates really get, not the ProcessType's name
// (#349): Standard, or none, holds them at utility, where a child can't
// leave it; Interactive gives default; Background and Adaptive put them in
// a background role. Reinstalling doesn't change Standard, so doctor names
// no install for it: asking for Interactive is the operator's decision.
func TestDoctorNamesTheQoSAGateReallyGets(t *testing.T) {
	h := boxHost{home: operatorHome(t), user: "op", goos: "darwin", systemDirs: []string{t.TempDir()}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(map[string]int{"op": 501})}
	dir := filepath.Join(h.home, "Library", "LaunchAgents")
	unit := func(kind string) string {
		u := daemonPlist("/srv/x", "", "/usr/bin")
		if kind == "" {
			return u
		}
		return strings.Replace(u, "</dict></plist>", "<key>ProcessType</key><string>"+kind+"</string></dict></plist>", 1)
	}
	for name, kind := range map[string]string{"std": "Standard", "none": "", "inter": "Interactive", "bg": "Background", "adapt": "Adaptive"} {
		writeUnit(t, filepath.Join(dir, boxLabelPrefix+name+".plist"), unit(kind))
	}

	var r doctorReport
	r.checkBoxQoS(h)
	out := r.String()

	for _, name := range []string{"std", "none"} {
		line := lineOf(out, "box "+name+":")
		if !reportHas(out, "warn", "box "+name+":") || !strings.Contains(line, "utility") || !strings.Contains(line, "#349") {
			t.Errorf("box %s gets utility QoS, doctor should warn and say so: %q", name, line)
		}
		if strings.Contains(line, "kiln box install") {
			t.Errorf("box %s: reinstalling keeps Standard, so it is no fix: %q", name, line)
		}
	}
	if line := lineOf(out, "box inter:"); !reportHas(out, "ok", "box inter:") || !strings.Contains(line, "default QoS") {
		t.Errorf("box inter gets default QoS: %q", line)
	}
	for _, name := range []string{"bg", "adapt"} {
		if !reportHas(out, "warn", "box "+name+":") || !strings.Contains(lineOf(out, "box "+name+":"), "background") {
			t.Errorf("box %s runs in a background role, not named: %q", name, lineOf(out, "box "+name+":"))
		}
	}
}

// The reinstall doctor prints names the warned box's directory, so it
// rewrites that box from wherever it is run (#425).
func TestQoSFixNamesTheBoxesOwnDirectory(t *testing.T) {
	for name, c := range map[string]struct{ unit, want string }{
		"an operator's box": {daemonPlist("/srv/my app", "", "/usr/bin"), "kiln box install --dir '/srv/my app'"},
		"a box user's box":  {daemonPlist("/srv/own", "_kiln-own", "/usr/bin"), "kiln box install --user _kiln-own --dir /srv/own"},
		"no directory in the unit": {`<plist version="1.0"><dict><key>Label</key><string>x</string></dict></plist>`,
			"kiln box install, run in the box's repository"},
	} {
		if got := qosFix([]byte(c.unit)); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}
