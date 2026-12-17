package cli

import (
	"bufio"
	"bytes"
	"html"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
)

// boxHost is what doctor needs to say which user each box runs as.
type boxHost struct {
	home       string   // this process's HOME
	user       string   // this process's user name
	systemDirs []string // where a box with its own user has its unit
	usersDir   string   // the users' homes, probed as a box user
}

func currentBoxHost() (boxHost, bool) {
	home, err := os.UserHomeDir()
	if err != nil {
		return boxHost{}, false
	}
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	return boxHost{home: home, user: name, systemDirs: boxSystemUnitDirs, usersDir: boxUsersDir}, true
}

// operatorUnits are the box units in this user's own launchd or systemd
// domain: they run as this user.
func operatorUnits(home string) []string {
	var units []string
	for _, pattern := range []string{
		filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"*.plist"),
		filepath.Join(home, ".config", "systemd", "user", boxLabelPrefix+"*.service"),
	} {
		found, _ := filepath.Glob(pattern)
		units = append(units, found...)
	}
	return units
}

// systemUnits are box units in a system domain: they run as the user they
// name, or as root.
func systemUnits(dirs []string) []string {
	var units []string
	for _, dir := range dirs {
		for _, ext := range []string{".plist", ".service"} {
			found, _ := filepath.Glob(filepath.Join(dir, boxLabelPrefix+"*"+ext))
			units = append(units, found...)
		}
	}
	return units
}

var plistUserName = regexp.MustCompile(`<key>UserName</key>\s*<string>([^<]*)</string>`)

// unitUser is the user a system unit runs as, or "" for root.
func unitUser(unit string) string {
	raw, err := os.ReadFile(unit) //nolint:gosec // a unit file kiln installed, found by its label
	if err != nil {
		return ""
	}
	if strings.HasSuffix(unit, ".plist") {
		if m := plistUserName.FindSubmatch(raw); m != nil {
			return html.UnescapeString(strings.TrimSpace(string(m[1])))
		}
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "User="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// credentialsIn lists the credential directories present under home.
func credentialsIn(home string) []string {
	var found []string
	for _, rel := range credentialDirs {
		if _, err := os.Stat(filepath.Join(home, rel)); err == nil {
			found = append(found, rel)
		}
	}
	return found
}

// reachableCredentials lists the credential directories this process can
// reach in any home under usersDir but its own: what a run of this user
// could read.
func reachableCredentials(usersDir, ownHome string) []string {
	entries, err := os.ReadDir(usersDir)
	if err != nil {
		return nil
	}
	var reach []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, ".") || name == "Shared" || name == "Guest" {
			continue
		}
		home := filepath.Join(usersDir, name)
		if samePath(home, ownHome) {
			continue
		}
		for _, rel := range credentialsIn(home) {
			reach = append(reach, filepath.Join(home, rel))
		}
	}
	return reach
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		a = ra
	}
	if rb, err := filepath.EvalSymlinks(b); err == nil {
		b = rb
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// checkBoxUsers says which user each installed box runs as (#227, ADR 0014).
//
// A box in this user's own launchd or systemd domain runs as this user, so
// every run it starts, a fork's included, has this HOME. A system unit runs
// as the user it names. When that is this user and this HOME holds
// credentials, it is no better. When doctor itself runs as a box's user, it
// probes the other homes for what that user can reach.
func (r *doctorReport) checkBoxUsers(h boxHost) {
	agents, daemons := operatorUnits(h.home), systemUnits(h.systemDirs)
	if len(agents) == 0 && len(daemons) == 0 {
		return
	}
	r.section("box users")
	for _, unit := range agents {
		dir, _ := unitWorkdir(unit)
		r.warn("box %s: runs as you (%s), so every run it starts, a fork's included, has your HOME "+
			"and can read ~/.kube, ~/.aws, ~/.ssh and your keychain — move it to its own user: "+
			"kiln box install --user _kiln --dir %s (ADR 0014)", unitBoxName(unit), h.user, dir)
	}
	asBoxUser := false
	for _, unit := range daemons {
		name, runAs := unitBoxName(unit), unitUser(unit)
		switch {
		case runAs == "":
			r.warn("box %s: its system unit %s names no user, so it runs as root — reinstall it "+
				"with kiln box install --user _kiln", name, unit)
		case runAs == h.user && len(credentialsIn(h.home)) > 0:
			r.warn("box %s: runs as %s, whose HOME %s holds %s: its untrusted runs share that HOME — "+
				"give it a dedicated user: kiln box install --user _kiln", name, runAs, h.home,
				strings.Join(credentialsIn(h.home), ", "))
		default:
			if runAs == h.user {
				asBoxUser = true
			}
			r.ok("box %s: runs as its own user %s", name, runAs)
		}
	}
	if !asBoxUser {
		return
	}
	reach := reachableCredentials(h.usersDir, h.home)
	for _, path := range reach {
		r.warn("%s can reach %s: its runs, a fork's included, can read it — close that home "+
			"(chmod 700) or move the credential", h.user, path)
	}
	if len(reach) == 0 {
		r.ok("%s reaches no other home's credentials under %s", h.user, h.usersDir)
	}
}

// unitBoxName is the box's name from its unit file.
func unitBoxName(unit string) string {
	return strings.TrimPrefix(strings.TrimSuffix(filepath.Base(unit), filepath.Ext(unit)), boxLabelPrefix)
}
