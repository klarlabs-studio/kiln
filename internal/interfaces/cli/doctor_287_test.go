package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
)

// dedicated is the account of a box user as the install script makes it.
func dedicated(home string, uid int) boxAccount {
	return boxAccount{Shell: "/usr/bin/false", Home: home, HomeUID: uid}
}

// fakeAccounts is a user database of accounts by name.
func fakeAccounts(m map[string]boxAccount) func(string) (boxAccount, error) {
	return func(name string) (boxAccount, error) {
		if a, ok := m[name]; ok {
			return a, nil
		}
		return boxAccount{}, errors.New("unknown user")
	}
}

func host287(t *testing.T, uids map[string]int, accounts map[string]boxAccount) boxHost {
	t.Helper()
	return boxHost{home: operatorHome(t), user: "op", goos: "darwin", systemDirs: []string{t.TempDir()}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(uids), lookupAccount: fakeAccounts(accounts)}
}

// A unit doctor cannot read is not a unit that runs as root: it says it
// cannot read it (#287, 1).
func TestDoctorSaysAnUnreadableUnitCannotBeRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	h := host287(t, map[string]int{"op": 501}, nil)
	unit := filepath.Join(h.systemDirs[0], boxLabelPrefix+"x.plist")
	writeUnit(t, unit, daemonPlist("/srv/x", "_kiln-x", "/usr/bin"))
	if err := os.Chmod(unit, 0); err != nil {
		t.Fatal(err)
	}
	var r doctorReport
	r.checkBoxUsers(h)
	line := lineOf(r.String(), "box x:")
	if strings.Contains(line, "as root") || !strings.Contains(line, "cannot read") {
		t.Errorf("an unreadable unit is reported as %q, want that it cannot be read", line)
	}
}

// Boxes are grouped by uid, not by user name: the operator's own agents,
// a daemon running as the operator, and two names of one uid all share a
// user (#287, 2).
func TestDoctorGroupsBoxesThatShareAUIDWhateverItsName(t *testing.T) {
	h := host287(t, map[string]int{"op": 501, "_kiln-p": 401, "_kiln-q": 401},
		map[string]boxAccount{"_kiln-p": dedicated("/Users/_kiln-p", 401), "_kiln-q": dedicated("/Users/_kiln-q", 401)})
	agents := filepath.Join(h.home, "Library", "LaunchAgents")
	for _, n := range []string{"a", "b"} {
		writeUnit(t, filepath.Join(agents, boxLabelPrefix+n+".plist"), daemonPlist(filepath.Join(h.home, "boxes", n), "", "/usr/bin"))
	}
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"c.plist"), daemonPlist("/srv/c", "op", "/usr/bin"))
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"p.plist"), daemonPlist("/srv/p", "_kiln-p", "/usr/bin"))
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"q.plist"), daemonPlist("/srv/q", "_kiln-q", "/usr/bin"))
	var r doctorReport
	r.checkBoxUsers(h)
	out := r.String()
	if line := lineOf(out, "share uid 501"); !strings.Contains(line, "boxes a, b, c share") {
		t.Errorf("the operator's boxes a, b and c are not named as sharing uid 501:\n%s", out)
	}
	if line := lineOf(out, "boxes p, q share"); !strings.Contains(line, "uid 401") || !strings.Contains(line, "_kiln-p") || !strings.Contains(line, "_kiln-q") {
		t.Errorf("boxes p and q, two names of uid 401, are not named as sharing it:\n%s", out)
	}
}

// A uid below the login range is not enough to be a box user of its own:
// doctor checks what the install script checks (#287, 3).
func TestDoctorChecksWhatMakesADedicatedBoxUser(t *testing.T) {
	for _, tc := range []struct {
		name    string
		account boxAccount
		service bool
		want    string
	}{
		{"admin", boxAccount{Shell: "/usr/bin/false", Home: "/Users/_kiln-x", HomeUID: 420, Admin: "admin"}, false, "admin"},
		{"shell", boxAccount{Shell: "/bin/zsh", Home: "/Users/_kiln-x", HomeUID: 420}, false, "/bin/zsh"},
		{"home", boxAccount{Shell: "/usr/bin/false", Home: "/var/empty", HomeUID: 0}, false, "/var/empty"},
		{"service", dedicated("/Users/_kiln-x", 420), true, "org.example.web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := host287(t, map[string]int{"op": 501, "_kiln-x": 420}, map[string]boxAccount{"_kiln-x": tc.account})
			writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"x.plist"), daemonPlist("/Users/_kiln-x/boxes/x", "_kiln-x", "/usr/bin"))
			if tc.service {
				writeUnit(t, filepath.Join(h.systemDirs[0], "org.example.web.plist"), daemonPlist("/srv/web", "_kiln-x", "/usr/bin"))
			}
			var r doctorReport
			r.checkBoxUsers(h)
			out := r.String()
			if !reportHas(out, "warn", "box x:") || !strings.Contains(lineOf(out, "box x:"), tc.want) {
				t.Errorf("box x's user is not warned about (%s):\n%s", tc.want, out)
			}
			if reportHas(out, "ok", "box x: runs as its own user") {
				t.Errorf("box x is still cleared as running as its own user:\n%s", out)
			}
		})
	}
	h := host287(t, map[string]int{"op": 501, "_kiln-x": 420}, map[string]boxAccount{"_kiln-x": dedicated("/Users/_kiln-x", 420)})
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"x.plist"), daemonPlist("/Users/_kiln-x/boxes/x", "_kiln-x", "/usr/bin"))
	var r doctorReport
	r.checkBoxUsers(h)
	if !reportHas(r.String(), "ok", "box x: runs as its own user") {
		t.Errorf("a dedicated box user is not cleared:\n%s", r.String())
	}
}

// On Linux a login account's box is confined by Landlock, not swept: the
// warning says so, not that nothing sweeps it (#287, 4).
func TestDoctorsLoginAccountWarningOnLinuxNamesLandlock(t *testing.T) {
	h := host287(t, map[string]int{"someone": 1001, "op": 1000}, nil)
	h.goos = "linux"
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"x.service"), "[Service]\nUser=someone\nWorkingDirectory=/srv/x\nExecStart=/usr/bin/kiln watch\n")
	var r doctorReport
	r.checkBoxUsers(h)
	line := lineOf(r.String(), "box x:")
	if strings.Contains(line, "no sweep") || !strings.Contains(line, "Landlock") {
		t.Errorf("linux login-account warning = %q, want Landlock named and no sweep claim", line)
	}
}

// When the box user's uid cannot be found, whose engine it is cannot be
// told: a note, not an ok (#287, 5).
func TestDoctorDoesNotClearAnEngineWhoseOwnerItCannotCompare(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h := host287(t, map[string]int{"op": 501}, nil)
	host := "unix://" + sock
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"x.plist"),
		unitWithEnv("/srv/x", "_kiln-gone", map[string]string{"DOCKER_HOST": host, containerguard.RecordVar: host}))
	var r doctorReport
	r.checkDockerPins(h)
	out := r.String()
	if reportHas(out, "ok", "box x:") || !reportHas(out, "?", "box x:") {
		t.Errorf("an engine whose box user is unknown is cleared:\n%s", out)
	}
}

// Doctor's fix quotes a directory the shell would split (review of #285).
func TestDoctorsFixQuotesTheDirectory(t *testing.T) {
	got := ownUserFix("x", "/srv/my box")
	if !strings.Contains(got, "--dir '/srv/my box'") {
		t.Errorf("fix = %q, want the directory quoted", got)
	}
}

// Whether another box runs as the user is a question the install answers or
// refuses: a unit it cannot read is not one that runs as someone else
// (review of #285).
func TestBoxUserInstallRefusesWhenAUnitCannotBeRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every file")
	}
	home := operatorHome(t)
	system := t.TempDir()
	prev := boxSystemUnitDirs
	boxSystemUnitDirs = []string{system}
	t.Cleanup(func() { boxSystemUnitDirs = prev })
	unit := filepath.Join(system, boxLabelPrefix+"other.plist")
	writeUnit(t, unit, daemonPlist("/srv/other", "_kiln-foo", "/usr/bin"))
	if err := os.Chmod(unit, 0); err != nil {
		t.Fatal(err)
	}
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "foo"), baseEnv(home), false, 5*time.Minute)
	_, err := newBoxUserPlan(shell, boxUserOptions{User: "auto", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Errorf("err = %v, want a refusal: whether box other runs as _kiln-foo cannot be told", err)
	}
}

// An explicit --user that another box runs as is refused too, and the root
// script checks the same itself, at the time it runs (review of #285).
func TestBoxUserRefusesAUserAnotherBoxRunsAsHoweverNamed(t *testing.T) {
	home := operatorHome(t)
	system := t.TempDir()
	prev := boxSystemUnitDirs
	boxSystemUnitDirs = []string{system}
	t.Cleanup(func() { boxSystemUnitDirs = prev })
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"other.plist"), daemonPlist("/srv/other", "_kiln-shared", "/usr/bin"))
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "foo"), baseEnv(home), false, 5*time.Minute)
	if _, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln-shared", Operator: "op", OperatorUID: 501, OperatorHome: home}); err == nil ||
		!strings.Contains(err.Error(), "other") {
		t.Errorf("err = %v, want --user _kiln-shared refused: box other runs as it", err)
	}
	for _, goos := range []string{"darwin", "linux"} {
		script := testPlan(t, goos, operatorHome(t)).script()
		if !strings.Contains(script, "already runs as $BOX_USER") {
			t.Errorf("%s: the root script does not refuse a user another box's unit runs as", goos)
		}
	}
}

// Doctor says, per box with its own user, what a trusted start's sweep
// without a record does: observe (log what it would end) unless the unit
// sets KILN_SWEEP_UNRECORDED=end.
func TestDoctorSaysWhatTheSweepWithoutARecordDoes(t *testing.T) {
	for want, extra := range map[string]string{
		"observes (logs what it would end, ends nothing; KILN_SWEEP_UNRECORDED=end in the unit ends it)": "",
		"ends what it finds (KILN_SWEEP_UNRECORDED=end)":                                                 `<key>KILN_SWEEP_UNRECORDED</key><string>end</string>`,
	} {
		h := host287(t, map[string]int{"op": 501, "_kiln-x": 420}, map[string]boxAccount{"_kiln-x": dedicated("/Users/_kiln-x", 420)})
		plist := strings.Replace(daemonPlist("/Users/_kiln-x/boxes/x", "_kiln-x", "/usr/bin"),
			"<key>PATH</key>", extra+"<key>PATH</key>", 1)
		writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"x.plist"), plist)
		var r doctorReport
		r.checkBoxUsers(h)
		if !reportHas(r.String(), "ok", "box x: its trusted starts' sweep without a record "+want) {
			t.Errorf("doctor does not say %q:\n%s", want, r.String())
		}
	}
}

// Doctor names where end mode has no effect or keeps trusted runs out, and
// says nothing about the sweep on Linux, where nothing sweeps (#262 review).
func TestDoctorWarnsWhereEndModeCannotWork(t *testing.T) {
	end := `<key>KILN_SWEEP_UNRECORDED</key><string>end</string>`
	write := func(t *testing.T, h boxHost, box, user, extra string) {
		t.Helper()
		plist := strings.Replace(daemonPlist("/Users/"+user+"/boxes/"+box, user, "/usr/bin"), "<key>PATH</key>", extra+"<key>PATH</key>", 1)
		writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+box+".plist"), plist)
	}
	t.Run("another box on the user", func(t *testing.T) {
		h := host287(t, map[string]int{"op": 501, "_kiln-x": 420}, map[string]boxAccount{"_kiln-x": dedicated("/Users/_kiln-x", 420)})
		write(t, h, "x", "_kiln-x", end)
		write(t, h, "y", "_kiln-x", "")
		var r doctorReport
		r.checkBoxUsers(h)
		if !reportHas(r.String(), "warn", "box x: KILN_SWEEP_UNRECORDED=end has no effect") {
			t.Errorf("doctor does not warn that end has no effect beside another box:\n%s", r.String())
		}
	})
	t.Run("an engine pinned", func(t *testing.T) {
		h := host287(t, map[string]int{"op": 501, "_kiln-x": 420}, map[string]boxAccount{"_kiln-x": dedicated("/Users/_kiln-x", 420)})
		write(t, h, "x", "_kiln-x", end+`<key>KILN_DOCKER_ENGINE</key><string>unix:///Users/_kiln-x/.colima/default/docker.sock</string>`)
		var r doctorReport
		r.checkBoxUsers(h)
		if !reportHas(r.String(), "warn", "box x: KILN_SWEEP_UNRECORDED=end keeps its trusted runs out while a docker engine is pinned") {
			t.Errorf("doctor does not warn that end refuses with an engine pinned:\n%s", r.String())
		}
	})
	t.Run("linux", func(t *testing.T) {
		h := host287(t, map[string]int{"op": 501, "_kiln-x": 420}, map[string]boxAccount{"_kiln-x": dedicated("/Users/_kiln-x", 420)})
		h.goos = "linux"
		write(t, h, "x", "_kiln-x", "")
		var r doctorReport
		r.checkBoxUsers(h)
		if strings.Contains(r.String(), "sweep without a record") {
			t.Errorf("doctor speaks of a sweep on Linux, where nothing sweeps:\n%s", r.String())
		}
	})
}
