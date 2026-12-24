package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// sharedPlist is a moved box's unit for dir, run as _kiln-sign, with
// KILN_SHARED_USER set to mark ("" leaves it out).
func sharedPlist(dir, mark string) string {
	const user = "_kiln-sign"
	env := "<key>PATH</key><string>/usr/bin</string>"
	if mark != "" {
		env += "<key>KILN_SHARED_USER</key><string>" + mark + "</string>"
	}
	return `<plist version="1.0"><dict><key>Label</key><string>x</string><key>UserName</key><string>` + user + `</string>` +
		`<key>ProgramArguments</key><array><string>/usr/local/bin/kiln</string><string>watch</string></array>` +
		`<key>WorkingDirectory</key><string>` + dir + `</string>` +
		`<key>EnvironmentVariables</key><dict>` + env + `</dict></dict></plist>`
}

// groupHost stands in the system unit directory and the user database: box
// other runs as _kiln-sign, marked as shared or not.
func groupHost(t *testing.T, mark string) (home string) {
	t.Helper()
	home = operatorHome(t)
	system := t.TempDir()
	prev, prevUID := boxSystemUnitDirs, boxUserUID
	boxSystemUnitDirs = []string{system}
	boxUserUID = fakeUIDs(map[string]int{"_kiln-sign": 412, "_kiln-alias": 412})
	t.Cleanup(func() { boxSystemUnitDirs, boxUserUID = prev, prevUID })
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"other.plist"),
		sharedPlist("/Users/_kiln-sign/boxes/other", mark))
	return home
}

func groupPlan(t *testing.T, home, user string, share bool) (*boxUserPlan, error) {
	t.Helper()
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "boxes", "foo"), baseEnv(home), false, 5*time.Minute)
	return newBoxUserPlan(shell, boxUserOptions{User: user, Operator: "op", OperatorUID: 501, OperatorHome: home,
		BoxHome: "/Users/" + user, ShareUser: share})
}

// ADR 0017 amendment 1: a user another box runs as is refused unless the
// operator chose to share it, and the refusal names the way.
func TestASharedUserNeedsShareUser(t *testing.T) {
	home := groupHost(t, "1")
	_, err := groupPlan(t, home, "_kiln-sign", false)
	if err == nil || !strings.Contains(err.Error(), "--share-user") || !strings.Contains(err.Error(), "other") {
		t.Fatalf("err = %v, want a refusal naming box other and --share-user", err)
	}
}

// With --share-user, the box joins: its unit carries the mark.
func TestShareUserJoinsAMarkedGroup(t *testing.T) {
	home := groupHost(t, "1")
	p, err := groupPlan(t, home, "_kiln-sign", true)
	if err != nil {
		t.Fatal(err)
	}
	if p.daemon.env["KILN_SHARED_USER"] != "1" {
		t.Errorf("unit env KILN_SHARED_USER = %q, want 1", p.daemon.env["KILN_SHARED_USER"])
	}
	if !strings.Contains(p.script(), "SHARE_USER=1\n") {
		t.Error("the script does not say the user is shared")
	}
}

// A box that already runs as the user without the mark was installed as
// its sole user: joining it is refused until it is reinstalled with the
// flag. Another name of the same uid stays refused whatever the flag.
func TestShareUserRefusesAnUnmarkedBoxAndAnAlias(t *testing.T) {
	home := groupHost(t, "")
	if _, err := groupPlan(t, home, "_kiln-sign", true); err == nil || !strings.Contains(err.Error(), "other") ||
		!strings.Contains(err.Error(), "KILN_SHARED_USER") {
		t.Errorf("err = %v, want a refusal: box other runs as _kiln-sign without the mark", err)
	}
	home = groupHost(t, "1")
	if _, err := groupPlan(t, home, "_kiln-alias", true); err == nil || !strings.Contains(err.Error(), "uid 412") {
		t.Errorf("err = %v, want another name of uid 412 refused", err)
	}
}

// The root script's step 0 lets a box join a user only with SHARE_USER=1
// and only beside units that carry the mark.
func TestTheRootScriptsUniquenessStepAllowsAMarkedGroup(t *testing.T) {
	ids := map[string]int{"_kiln-sign": 412}
	unit := func(t *testing.T, goos, mark string) string {
		dir := t.TempDir()
		if goos == "darwin" {
			writeUnit(t, filepath.Join(dir, boxLabelPrefix+"other.plist"), sharedPlist("/srv/other", mark))
			return dir
		}
		body := "[Service]\nUser=_kiln-sign\n"
		if mark != "" {
			body += systemdEnvironment("KILN_SHARED_USER", mark) + "\n"
		}
		writeUnit(t, filepath.Join(dir, boxLabelPrefix+"other.service"), body+"ExecStart=/usr/bin/kiln watch\n")
		return dir
	}
	for _, goos := range []string{"darwin", "linux"} {
		for name, c := range map[string]struct {
			share, mark string
			ok          bool
			says        string
		}{
			"shared beside a marked box":    {share: "1", mark: "1", ok: true},
			"not shared":                    {share: "0", mark: "1", says: "--share-user"},
			"shared beside an unmarked box": {share: "1", mark: "", says: "KILN_SHARED_USER"},
			"shared beside a mark of 0":     {share: "1", mark: "0", says: "KILN_SHARED_USER"},
		} {
			t.Run(goos+"/"+name, func(t *testing.T) {
				if goos == "darwin" && runtime.GOOS != "darwin" {
					t.Skip("runs plutil")
				}
				t.Setenv("SHARE_USER", c.share)
				out, err := runUniqueStep(t, goos, unit(t, goos, c.mark), "_kiln-sign", ids)
				if (err == nil) != c.ok || !strings.Contains(out, c.says) {
					t.Errorf("err %v, out %q", err, out)
				}
			})
		}
	}
}

// Doctor reports boxes that share a user on purpose, all marked, instead
// of warning; it still warns while one of them lacks the mark.
func TestDoctorReportsADeliberateGroup(t *testing.T) {
	for name, c := range map[string]struct {
		marks [2]string
		warn  bool
	}{
		"all marked":   {marks: [2]string{"1", "1"}},
		"one unmarked": {marks: [2]string{"1", ""}, warn: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := host287(t, map[string]int{"op": 501, "_kiln-sign": 412},
				map[string]boxAccount{"_kiln-sign": dedicated("/Users/_kiln-sign", 412)})
			for i, box := range []string{"a", "b"} {
				writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+box+".plist"),
					sharedPlist("/Users/_kiln-sign/boxes/"+box, c.marks[i]))
			}
			var r doctorReport
			r.checkBoxUsers(h)
			out := r.String()
			if got := reportHas(out, "warn", "share uid 412"); got != c.warn {
				t.Errorf("warns = %v, want %v:\n%s", got, c.warn, out)
			}
			if c.warn && !reportHas(out, "warn", "b lack KILN_SHARED_USER=1") {
				t.Errorf("the warning does not name the unmarked box:\n%s", out)
			}
			if !c.warn && !reportHas(out, "ok", "boxes a, b share _kiln-sign on purpose") {
				t.Errorf("no report of the deliberate group:\n%s", out)
			}
		})
	}
}

// --share-user is for kiln box install --user only.
func TestShareUserIsForInstallUser(t *testing.T) {
	for _, args := range [][]string{
		{"box", "install", "--share-user", "--dir", t.TempDir()},
		{"box", "status", "--share-user", "--dir", t.TempDir()},
	} {
		_, errOut, code := capture(t, args...)
		if code != ExitUsage || !strings.Contains(errOut, "--share-user is for") {
			t.Errorf("%v: code %d, stderr %q", args, code, errOut)
		}
	}
}

// `kiln box install --user X --share-user` reaches the plan: the script it
// writes says the user is shared.
func TestBoxInstallTakesShareUser(t *testing.T) {
	home := operatorHome(t)
	recordingStubs(t)
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	repo.Git("remote", "add", "origin", "git@github.com:acme/app.git")
	installedAgent(t, goosOfHost(t), home, repo.Dir, baseEnv(home), false, 5*time.Minute)
	script := filepath.Join(t.TempDir(), "migrate.sh")
	out, errOut, code := capture(t, "box", "install", "--user", "_kiln-sign", "--share-user", "--dir", repo.Dir, "--script", script)
	if code != ExitOK {
		t.Fatalf("code %d\n%s\n%s", code, out, errOut)
	}
	raw, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "SHARE_USER=1\n") || !strings.Contains(string(raw), sharedUserVar) {
		t.Errorf("the script does not share the user:\n%s", raw)
	}
}

// movedSharedBox is a box moved to the shared user _kiln-sign: its system
// unit carries the mark. It returns the checkout and the unit.
func movedSharedBox(t *testing.T) (repo, unit string) {
	t.Helper()
	system := t.TempDir()
	prev, prevHome := boxSystemUnitDirs, boxUserHome
	boxSystemUnitDirs = []string{system}
	boxUserHome = func(name string) (string, error) { return "/Users/" + name, nil }
	t.Cleanup(func() { boxSystemUnitDirs, boxUserHome = prev, prevHome })
	r := gittest.New(t)
	r.Commit("first", "a.txt", "a\n")
	label := boxLabelPrefix + sanitise(filepath.Base(r.Dir))
	unit = filepath.Join(system, label+".plist")
	writeUnit(t, unit, sharedPlist(r.Dir, "1"))
	return r.Dir, unit
}

// Neither kiln box repin nor a plain reinstall changes a moved box's mark:
// repin prints steps for its two engine values alone, and a plain install
// refuses a box that runs from a system unit instead of writing an agent
// beside it. The mark is changed only on purpose, by a move.
func TestTheMarkIsNeverDroppedSilently(t *testing.T) {
	t.Run("repin", func(t *testing.T) {
		operatorHome(t)
		recordingStubs(t)
		repo, unit := movedSharedBox(t)
		before, _ := os.ReadFile(unit)
		out, errOut, code := capture(t, "box", "repin", "--docker-host", "unix:///Users/_kiln-sign/.colima/default/docker.sock", "--dir", repo)
		if code != ExitOK {
			t.Fatalf("code %d:\n%s%s", code, out, errOut)
		}
		if strings.Contains(out, sharedUserVar) {
			t.Errorf("repin touches %s:\n%s", sharedUserVar, out)
		}
		if after, _ := os.ReadFile(unit); string(after) != string(before) {
			t.Error("repin changed the unit itself")
		}
	})
	t.Run("a plain reinstall", func(t *testing.T) {
		home := operatorHome(t)
		calls := recordingStubs(t)
		stubDocker(t, "", nil)
		repo, unit := movedSharedBox(t)
		before, _ := os.ReadFile(unit)
		_, errOut, code := capture(t, "box", "install", "--dir", repo)
		if code == ExitOK || !strings.Contains(errOut, "runs as its own user") {
			t.Errorf("code %d, stderr %q: want a refusal, the box runs from its system unit", code, errOut)
		}
		if after, _ := os.ReadFile(unit); string(after) != string(before) {
			t.Error("the system unit changed")
		}
		if entries, _ := os.ReadDir(filepath.Join(home, "Library", "LaunchAgents")); len(entries) > 0 {
			t.Errorf("an agent was written beside the moved box: %v", entries)
		}
		if raw, err := os.ReadFile(calls); err == nil {
			t.Errorf("install ran tools:\n%s", raw)
		}
	})
}

// Root makes the shared user's run lock when a box joins the user: a file
// of root's, mode 0644, in a directory of root's, mode 0755, under
// ancestors of root's nobody else can write and no symlink. A box with its
// own user gets none.
func TestJoiningASharedUserMakesRootsRunLock(t *testing.T) {
	home := groupHost(t, "1")
	p, err := groupPlan(t, home, "_kiln-sign", true)
	if err != nil {
		t.Fatal(err)
	}
	script := p.script()
	for _, want := range []string{
		"USER_LOCK='/Library/Application Support/kiln/locks/_kiln-sign.lock'\n",
		"above the user's run lock, is a symlink",
		"above the user's run lock, is not owned by root",
		"above the user's run lock, is writable by others",
		`/usr/sbin/chown 0:0 "$USER_LOCK_DIR"`,
		`/bin/chmod 755 "$USER_LOCK_DIR"`,
		`/usr/sbin/chown 0:0 "$USER_LOCK"`,
		`/bin/chmod 644 "$USER_LOCK"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the script lacks %q", want)
		}
	}
	if i, j := strings.Index(script, "USER_LOCK="), strings.Index(script, "# 7. The new unit"); i < 0 || j < 0 || i > j {
		t.Error("the run lock must exist before the unit that needs it")
	}
	path := filepath.Join(t.TempDir(), "s.sh")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/sh", "-n", path).CombinedOutput(); err != nil { //nolint:gosec // syntax check only, never run
		t.Errorf("sh -n: %v\n%s", err, out)
	}

	own, err := groupPlan(t, groupHost(t, ""), "_kiln-foo", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(own.script(), "USER_LOCK=") {
		t.Error("a box with its own user got a run lock")
	}
}

// Doctor checks root's run lock for every user a marked box runs as, a
// group of one included: without it the user's runs fail.
func TestDoctorChecksASharedUsersRunLock(t *testing.T) {
	for name, c := range map[string]struct {
		boxes []string
		lock  error
	}{
		"group, lock in place": {boxes: []string{"a", "b"}},
		"group, no lock":       {boxes: []string{"a", "b"}, lock: lock.ErrUnsafeUserLock},
		"one box, no lock":     {boxes: []string{"a"}, lock: lock.ErrUnsafeUserLock},
	} {
		t.Run(name, func(t *testing.T) {
			saved := checkUserLock
			var asked []string
			checkUserLock = func(user string) error { asked = append(asked, user); return c.lock }
			t.Cleanup(func() { checkUserLock = saved })
			h := host287(t, map[string]int{"op": 501, "_kiln-sign": 412},
				map[string]boxAccount{"_kiln-sign": dedicated("/Users/_kiln-sign", 412)})
			for _, box := range c.boxes {
				writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+box+".plist"),
					sharedPlist("/Users/_kiln-sign/boxes/"+box, "1"))
			}
			var r doctorReport
			r.checkBoxUsers(h)
			out := r.String()
			if len(asked) != 1 || asked[0] != "_kiln-sign" {
				t.Errorf("checked the run lock of %v, want [_kiln-sign]", asked)
			}
			if got := reportHas(out, "FAIL", "run lock"); got != (c.lock != nil) {
				t.Errorf("fails on the run lock = %v, want %v:\n%s", got, c.lock != nil, out)
			}
		})
	}
}

// box install --share-user says when the user's run lock is not in place:
// the script makes it, and until then the user's runs fail.
func TestShareUserSaysWhenTheRunLockIsMissing(t *testing.T) {
	for name, c := range map[string]struct {
		lock error
		note bool
	}{
		"missing":  {lock: lock.ErrUnsafeUserLock, note: true},
		"in place": {},
	} {
		t.Run(name, func(t *testing.T) {
			saved := checkUserLock
			checkUserLock = func(string) error { return c.lock }
			t.Cleanup(func() { checkUserLock = saved })
			p, err := groupPlan(t, groupHost(t, "1"), "_kiln-sign", true)
			if err != nil {
				t.Fatal(err)
			}
			got := slices.ContainsFunc(p.notes, func(n string) bool { return strings.Contains(n, "run lock is not in place") })
			if got != c.note {
				t.Errorf("notes %q: a note on the run lock = %v, want %v", p.notes, got, c.note)
			}
		})
	}
}
