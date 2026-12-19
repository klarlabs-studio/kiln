package cli

import (
	"html"
	"path/filepath"
	"strings"
	"testing"
)

// unitWithEnv is a launchd unit for workdir with env, run as user ("" for a
// LaunchAgent, which runs as the operator).
func unitWithEnv(workdir, user string, env map[string]string) string {
	var u, vars strings.Builder
	if user != "" {
		u.WriteString("<key>UserName</key><string>" + user + "</string>")
	}
	for k, v := range env {
		vars.WriteString("<key>" + k + "</key><string>" + html.EscapeString(v) + "</string>")
	}
	return `<plist version="1.0"><dict><key>Label</key><string>x</string>` + u.String() +
		`<key>ProgramArguments</key><array><string>/usr/local/bin/kiln</string><string>watch</string></array>` +
		`<key>WorkingDirectory</key><string>` + workdir + `</string>` +
		`<key>EnvironmentVariables</key><dict>` + vars.String() + `</dict></dict></plist>`
}

func gitGuardHost(t *testing.T) (boxHost, string) {
	t.Helper()
	home := operatorHome(t)
	return boxHost{home: home, user: "op", goos: "darwin", systemDirs: []string{t.TempDir()}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(map[string]int{"_kiln": 401, "op": 501}),
		lookupHome: func(name string) (string, error) {
			return "/Users/" + name, nil
		}}, home
}

// A trusted run checks the user's global git configuration against every
// record in its own gitguard directory. Boxes of one user that keep their
// records in different directories never see each other's: what one box's
// untrusted run plants in ~/.gitconfig does not stop the others' trusted
// runs (#266). Doctor names the split, per user.
func TestDoctorWarnsWhenBoxesOfOneUserKeepTheirGitGuardRecordsApart(t *testing.T) {
	h, home := gitGuardHost(t)
	agents := filepath.Join(home, "Library", "LaunchAgents")
	writeUnit(t, filepath.Join(agents, boxLabelPrefix+"plain.plist"), unitWithEnv("/srv/plain", "", nil))
	writeUnit(t, filepath.Join(agents, boxLabelPrefix+"moved.plist"),
		unitWithEnv("/srv/moved", "", map[string]string{"KILN_GITGUARD_DIR": "/var/kiln/elsewhere"}))
	// Two boxes of _kiln: one says its HOME, the other has it from the user
	// database. Both resolve to the same default: no split.
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"one.plist"),
		unitWithEnv("/Users/_kiln/boxes/one", "_kiln", map[string]string{"HOME": "/Users/_kiln"}))
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"two.plist"),
		unitWithEnv("/Users/_kiln/boxes/two", "_kiln", nil))

	var r doctorReport
	r.checkGitGuardDirs(h)
	out := r.String()

	if !reportHas(out, "warn", "op") || !strings.Contains(out, "plain") || !strings.Contains(out, "moved") ||
		!strings.Contains(out, "/var/kiln/elsewhere") {
		t.Errorf("doctor did not name the operator's boxes that keep their records apart:\n%s", out)
	}
	if reportHas(out, "warn", "_kiln") {
		t.Errorf("doctor flagged _kiln's boxes, which share the default directory:\n%s", out)
	}
}

// The default named in full is the default: no split.
func TestDoctorTakesTheDefaultGitGuardDirNamedInFullForTheDefault(t *testing.T) {
	h, home := gitGuardHost(t)
	agents := filepath.Join(home, "Library", "LaunchAgents")
	writeUnit(t, filepath.Join(agents, boxLabelPrefix+"plain.plist"), unitWithEnv("/srv/plain", "", nil))
	writeUnit(t, filepath.Join(agents, boxLabelPrefix+"named.plist"), unitWithEnv("/srv/named", "",
		map[string]string{"KILN_GITGUARD_DIR": filepath.Join(home, "Library", "Caches", "kiln", "gitguard")}))
	// A unit's own HOME decides its default, over the user database's.
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"homed.plist"),
		unitWithEnv("/srv/boxes/homed", "_kiln", map[string]string{"HOME": "/srv/kilnhome"}))
	writeUnit(t, filepath.Join(h.systemDirs[0], boxLabelPrefix+"full.plist"), unitWithEnv("/srv/boxes/full", "_kiln",
		map[string]string{"KILN_GITGUARD_DIR": "/srv/kilnhome/Library/Caches/kiln/gitguard"}))

	var r doctorReport
	r.checkGitGuardDirs(h)
	if out := r.String(); strings.Contains(out, "warn") {
		t.Errorf("doctor warned about boxes that share the default directory:\n%s", out)
	}
}

// A unit with a relative KILN_GITGUARD_DIR is a box that refuses to start.
func TestDoctorWarnsAboutARelativeGitGuardDirInAUnit(t *testing.T) {
	h, home := gitGuardHost(t)
	writeUnit(t, filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"rel.plist"),
		unitWithEnv("/srv/rel", "", map[string]string{"KILN_GITGUARD_DIR": "gitguard"}))

	var r doctorReport
	r.checkGitGuardDirs(h)
	if out := r.String(); !reportHas(out, "warn", "box rel:") || !strings.Contains(out, "absolute") {
		t.Errorf("doctor did not flag the relative KILN_GITGUARD_DIR:\n%s", out)
	}
}
