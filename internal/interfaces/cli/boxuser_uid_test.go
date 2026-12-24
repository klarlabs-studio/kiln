package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// No two boxes share a uid (ADR 0017), whatever names the uid goes by: a
// second RecordName, or a duplicate UniqueID, is the same user (review of
// #289).
func TestBoxUserRefusesAUIDAnotherBoxRunsAsUnderAnotherName(t *testing.T) {
	home := operatorHome(t)
	system := t.TempDir()
	prev, prevUID := boxSystemUnitDirs, boxUserUID
	boxSystemUnitDirs = []string{system}
	boxUserUID = fakeUIDs(map[string]int{"_kiln-alias": 410, "_kiln-foo": 410, "_kiln-bar": 411})
	t.Cleanup(func() { boxSystemUnitDirs, boxUserUID = prev, prevUID })
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"other.plist"), daemonPlist("/srv/other", "_kiln-alias", "/usr/bin"))

	shell := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "foo"), baseEnv(home), false, 5*time.Minute)
	_, err := newBoxUserPlan(shell, boxUserOptions{User: "auto", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err == nil || !strings.Contains(err.Error(), "uid 410") || !strings.Contains(err.Error(), "other") {
		t.Errorf("err = %v, want _kiln-foo refused: box other runs as uid 410 under another name", err)
	}
	bar := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "bar"), baseEnv(home), false, 5*time.Minute)
	if _, err := newBoxUserPlan(bar, boxUserOptions{User: "auto", Operator: "op", OperatorUID: 501, OperatorHome: home}); err != nil {
		t.Errorf("_kiln-bar, uid 411, refused: %v", err)
	}
}

// The root script compares uids too, and stops on a unit it cannot parse
// rather than taking it for one without a user (review of #289).
func TestTheRootScriptComparesUIDsAndStopsOnAnUnparsableUnit(t *testing.T) {
	for goos, wants := range map[string][]string{
		"darwin": {"/usr/bin/plutil -lint -s \"$f\"", "cannot parse", "/usr/bin/id -u -- \"$u\"", "/usr/bin/id -u -- \"$BOX_USER\""},
		"linux":  {"cannot read", "/usr/bin/id -u -- \"$u\"", "/usr/bin/id -u -- \"$BOX_USER\""},
	} {
		script := testPlan(t, goos, operatorHome(t)).script()
		for _, want := range wants {
			if !strings.Contains(script, want) {
				t.Errorf("%s: the root script lacks %q", goos, want)
			}
		}
		if strings.Contains(script, "UserName raw -o - \"$f\" 2>/dev/null)\" = \"$BOX_USER\"") {
			t.Errorf("%s: the root script still compares names, with parse errors silenced", goos)
		}
	}
}

// Whether a box user runs another service is answered or refused: a unit
// directory or unit doctor cannot read does not clear it (review of #289).
func TestDoctorDoesNotClearABoxUserWhoseServicesItCannotRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	h := host287(t, map[string]int{"op": 501, "_kiln-x": 420}, map[string]boxAccount{"_kiln-x": dedicated("/Users/_kiln-x", 420)})
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"x.plist"), daemonPlist("/Users/_kiln-x/boxes/x", "_kiln-x", "/usr/bin"))
	other := filepath.Join(h.systemDirs[0], "org.example.web.plist")
	writeUnit(t, other, daemonPlist("/srv/web", "_kiln-x", "/usr/bin"))
	if err := os.Chmod(other, 0); err != nil {
		t.Fatal(err)
	}
	var r doctorReport
	r.checkBoxUsers(h)
	out := r.String()
	if reportHas(out, "ok", "box x: runs as its own user") || !strings.Contains(lineOf(out, "box x:"), "cannot read") {
		t.Errorf("box x is cleared though a unit that may run as _kiln-x cannot be read:\n%s", out)
	}
}

// A home that is a symlink is not the box user's own, whoever owns what it
// points to (review of #289).
func TestDoctorDoesNotTakeASymlinkedHomeAsTheBoxUsers(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if got := homeOwner(link); got != -1 {
		t.Errorf("homeOwner(symlink) = %d, want -1", got)
	}
	if got := homeOwner(real); got != os.Getuid() {
		t.Errorf("homeOwner(dir) = %d, want %d", got, os.Getuid())
	}
}

// No test reads the machine's real system unit directories (review of
// #289): TestMain points them at a temporary directory.
func TestTheSuiteReadsNoRealUnitDirectory(t *testing.T) {
	for _, real := range []string{"/Library/LaunchDaemons", "/etc/systemd/system"} {
		if slices.Contains(boxSystemUnitDirs, real) {
			t.Errorf("boxSystemUnitDirs = %v: the suite reads %s", boxSystemUnitDirs, real)
		}
	}
}

// runUniqueStep runs the root script's step 0 for goos against the unit
// directory dir, as root would when the script runs: the units in dir are
// other boxes', and ids maps user names to uids (`id -u`).
func runUniqueStep(t *testing.T, goos, dir, boxUser string, ids map[string]int) (string, error) {
	t.Helper()
	script := testPlan(t, goos, operatorHome(t)).script()
	start := strings.Index(script, "BOX_UID=$(")
	end := strings.Index(script[start:], "\ndone\n")
	if start < 0 || end < 0 {
		t.Fatal("the root script has no uniqueness step")
	}
	step := script[start : start+end+len("\ndone\n")]
	tl := darwinTools
	if goos == "linux" {
		tl = linuxTools
	}
	step = strings.ReplaceAll(step, tl.id, "idstub")
	step = strings.ReplaceAll(step, tl.sed, "/usr/bin/sed")
	step = strings.ReplaceAll(step, tl.dirname, "/usr/bin/dirname")
	cases := ""
	for name, uid := range ids {
		cases += sq(name) + ") echo " + strconv.Itoa(uid) + " ;; "
	}
	prog := "set -eu\ndie() { echo \"$*\"; exit 1; }\n" +
		// A name is never read as an option: id gets -- before it (#293 review).
		"idstub() { [ \"$2\" = -- ] || { echo \"id without --: $*\"; exit 2; }; case \"$3\" in " + cases + "*) return 1 ;; esac; }\n" +
		"SHARE_USER=${SHARE_USER:-0}\nBOX_USER=" + sq(boxUser) + "\nDAEMON_UNIT=" + sq(filepath.Join(dir, boxLabelPrefix+"me.unit")) + "\n" + step
	out, err := exec.Command("/bin/sh", "-c", prog).CombinedOutput()
	return string(out), err
}

// The root script refuses a uid another box's unit runs as under another
// name, and a unit it cannot read or parse (review of #289): run, not read.
func TestTheRootScriptsUniquenessStepRuns(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("runs plutil")
	}
	ids := map[string]int{"_kiln-alias": 410, "_kiln-foo": 410, "_kiln-bar": 411}
	units := func(t *testing.T, name, body string) string {
		dir := t.TempDir()
		writeUnit(t, filepath.Join(dir, boxLabelPrefix+name), body)
		return dir
	}
	plist := daemonPlist("/srv/other", "_kiln-alias", "/usr/bin")
	if out, err := runUniqueStep(t, "darwin", units(t, "other.plist", plist), "_kiln-foo", ids); err == nil || !strings.Contains(out, "uid 410") {
		t.Errorf("darwin: another name of uid 410 passed: %v %s", err, out)
	}
	if out, err := runUniqueStep(t, "darwin", units(t, "other.plist", plist), "_kiln-bar", ids); err != nil {
		t.Errorf("darwin: uid 411, alone, refused: %v %s", err, out)
	}
	if out, err := runUniqueStep(t, "darwin", units(t, "other.plist", "<plist><dict><key>UserName"), "_kiln-bar", ids); err == nil || !strings.Contains(out, "cannot parse") {
		t.Errorf("darwin: an unparsable unit passed: %v %s", err, out)
	}
	// plutil -lint accepts a bare-text (OpenStep) string; a unit must be a
	// dictionary with a Label (#293 review).
	if out, err := runUniqueStep(t, "darwin", units(t, "other.plist", "hello\n"), "_kiln-bar", ids); err == nil || !strings.Contains(out, "not a launchd") {
		t.Errorf("darwin: a bare-text unit passed: %v %s", err, out)
	}
	service := "[Service]\nUser=_kiln-alias\nExecStart=/usr/bin/kiln watch\n"
	if out, err := runUniqueStep(t, "linux", units(t, "other.service", service), "_kiln-foo", ids); err == nil || !strings.Contains(out, "uid 410") {
		t.Errorf("linux: another name of uid 410 passed: %v %s", err, out)
	}
	if os.Getuid() != 0 {
		dir := units(t, "other.service", service)
		if err := os.Chmod(filepath.Join(dir, boxLabelPrefix+"other.service"), 0); err != nil {
			t.Fatal(err)
		}
		if out, err := runUniqueStep(t, "linux", dir, "_kiln-bar", ids); err == nil || !strings.Contains(out, "cannot read") {
			t.Errorf("linux: an unreadable unit passed: %v %s", err, out)
		}
	}
}

// A unit directory doctor cannot list does not clear a box user either.
func TestDoctorDoesNotClearABoxUserWhenAUnitDirectoryCannotBeListed(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root lists every directory")
	}
	h := host287(t, map[string]int{"op": 501, "_kiln-x": 420}, map[string]boxAccount{"_kiln-x": dedicated("/Users/_kiln-x", 420)})
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"x.plist"), daemonPlist("/Users/_kiln-x/boxes/x", "_kiln-x", "/usr/bin"))
	closed := t.TempDir()
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	h.systemDirs = append(h.systemDirs, closed)
	var r doctorReport
	r.checkBoxUsers(h)
	if reportHas(r.String(), "ok", "box x: runs as its own user") {
		t.Errorf("box x is cleared though %s cannot be listed:\n%s", closed, r.String())
	}
}
