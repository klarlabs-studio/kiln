package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
)

// Two boxes on one user reach each other: each one's runs can write the
// other's clone, ledger and guard records (ADR 0017). Doctor names the
// boxes that share a user, and the fix; a box on a user of its own is not
// named.
func TestDoctorWarnsAboutBoxesThatShareAUser(t *testing.T) {
	h := boxHost{home: operatorHome(t), user: "op", goos: "darwin", systemDirs: []string{t.TempDir()}, usersDir: t.TempDir(),
		lookupUID:     fakeUIDs(map[string]int{"_kiln": 401, "_kiln-c": 402, "op": 501}),
		lookupAccount: fakeAccounts(map[string]boxAccount{"_kiln": dedicated("/Users/_kiln", 401), "_kiln-c": dedicated("/Users/_kiln-c", 402)})}
	for name, user := range map[string]string{"a": "_kiln", "b": "_kiln", "c": "_kiln-c"} {
		writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+name+".plist"),
			daemonPlist("/Users/"+user+"/boxes/"+name, user, "/usr/bin"))
	}
	var r doctorReport
	r.checkBoxUsers(h)
	out := r.String()
	shared := lineOf(out, "share uid 401 (_kiln)")
	if !strings.HasPrefix(strings.TrimSpace(shared), "warn") || !strings.Contains(shared, "a, b") ||
		!strings.Contains(shared, "--user auto") || !strings.Contains(shared, "ADR 0017") {
		t.Errorf("doctor does not name boxes a and b sharing _kiln, and the fix:\n%s", out)
	}
	if strings.Contains(out, "(_kiln-c)") {
		t.Errorf("doctor names box c, alone on its user:\n%s", out)
	}
}

// A box running as a login account (uid 500 and up) gets no sweep: what its
// untrusted runs leave outside their process group outlives them (#237).
func TestDoctorSaysALoginAccountsBoxIsNotSwept(t *testing.T) {
	h := boxHost{home: operatorHome(t), user: "op", goos: "darwin", systemDirs: []string{t.TempDir()}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(map[string]int{"someone": 502, "op": 501})}
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"x.plist"), daemonPlist("/srv/x", "someone", "/usr/bin"))
	var r doctorReport
	r.checkBoxUsers(h)
	if line := lineOf(r.String(), "box x:"); !strings.Contains(line, "no sweep") || !strings.Contains(line, "#237") {
		t.Errorf("doctor does not say box x is not swept (#237): %q", line)
	}
}

// A box's engine is its own when its box user owns the socket (ADR 0017):
// an engine another account runs reaches, through the containers the box
// starts, whatever that account reaches.
func TestDoctorSaysWhetherABoxsEngineIsItsOwn(t *testing.T) {
	sockets := t.TempDir()
	mine := filepath.Join(sockets, "docker.sock")
	if err := os.WriteFile(mine, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	me := os.Getuid()
	h := boxHost{home: operatorHome(t), user: "op", goos: "darwin", systemDirs: []string{t.TempDir()}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(map[string]int{"_kiln-own": me, "_kiln-other": me + 1})}
	host := "unix://" + mine
	pinned := map[string]string{"DOCKER_HOST": host, containerguard.RecordVar: host}
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"own.plist"), unitWithEnv("/srv/own", "_kiln-own", pinned))
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"other.plist"), unitWithEnv("/srv/other", "_kiln-other", pinned))
	var r doctorReport
	r.checkDockerPins(h)
	out := r.String()
	if line := lineOf(out, "box own:"); !reportHas(out, "ok", "box own:") || !strings.Contains(line, "its own") || strings.Contains(line, "not its own") {
		t.Errorf("box own's engine is not reported as its own: %q", line)
	}
	if !reportHas(out, "warn", "box other:") || !strings.Contains(lineOf(out, "box other:"), "not its own") {
		t.Errorf("box other's engine, another account's, is not warned about:\n%s", out)
	}
}
