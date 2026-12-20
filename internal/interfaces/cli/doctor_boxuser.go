package cli

import (
	"bufio"
	"bytes"
	"errors"
	"html"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// boxHost is what doctor needs to say which user each box runs as.
type boxHost struct {
	home       string   // this process's HOME
	user       string   // this process's user name
	goos       string   // decides what a login account's uid looks like
	systemDirs []string // where a box with its own user has its unit
	usersDir   string   // the users' homes, probed as a box user
	// lookupUID is the user database: a name's uid.
	lookupUID func(name string) (int, error)
	// lookupHome is the user database: a name's home directory.
	lookupHome func(name string) (string, error)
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
	return boxHost{
		home: home, user: name, goos: runtime.GOOS, systemDirs: boxSystemUnitDirs, usersDir: boxUsersDir,
		lookupUID: func(n string) (int, error) {
			u, err := user.Lookup(n)
			if err != nil {
				return 0, err
			}
			return strconv.Atoi(u.Uid)
		},
		lookupHome: func(n string) (string, error) {
			u, err := user.Lookup(n)
			if err != nil {
				return "", err
			}
			return u.HomeDir, nil
		},
	}, true
}

// firstLoginUID is where login accounts start: 501 for the first macOS
// user, 1000 on Linux. A dedicated box user is a system account below it.
func firstLoginUID(goos string) int {
	if goos == "darwin" {
		return 500
	}
	return 1000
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

// unitTools are the directories a system unit runs tools from: its PATH
// and the directory of the kiln binary it starts.
func unitTools(unit string) []string {
	raw, err := os.ReadFile(unit) //nolint:gosec // as above
	if err != nil {
		return nil
	}
	var path, exe string
	if strings.HasSuffix(unit, ".plist") {
		if m := plistEnvDict.FindSubmatch(raw); m != nil {
			for _, e := range plistEnvEntry.FindAllSubmatch(m[1], -1) {
				if string(e[1]) == "PATH" {
					path = unescapeXML(string(e[2]))
				}
			}
		}
		if m := plistArgs.FindSubmatch(raw); m != nil {
			if s := plistString.FindSubmatch(m[1]); s != nil {
				exe = unescapeXML(string(s[1]))
			}
		}
	} else {
		for line := range strings.SplitSeq(string(raw), "\n") {
			line = strings.Trim(strings.TrimSpace(line), `"`)
			if v, ok := strings.CutPrefix(line, "Environment=\"PATH="); ok {
				path = systemdUnescape(strings.TrimSuffix(v, `"`))
			} else if v, ok := strings.CutPrefix(line, "Environment=PATH="); ok {
				path = systemdUnescape(v)
			} else if v, ok := strings.CutPrefix(line, "ExecStart="); ok {
				if f := strings.Fields(v); len(f) > 0 {
					exe = systemdUnescape(f[0])
				}
			}
		}
	}
	var dirs []string
	for d := range strings.SplitSeq(path, string(os.PathListSeparator)) {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	if exe != "" {
		dirs = append(dirs, filepath.Dir(exe))
	}
	return dirs
}

// ownerUID is the uid that owns path.
func ownerUID(path string) (int, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("no owner")
	}
	return int(st.Uid), nil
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
// reach in any directory under usersDir but its own home, /Users/Shared
// included: what a run of this user could read.
func reachableCredentials(usersDir, ownHome string) []string {
	entries, err := os.ReadDir(usersDir)
	if err != nil {
		return nil
	}
	var reach []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		home := filepath.Join(usersDir, name)
		if sameDir(home, ownHome) {
			continue
		}
		for _, rel := range credentialsIn(home) {
			reach = append(reach, filepath.Join(home, rel))
		}
	}
	return reach
}

// checkBoxUsers says which user each installed box runs as (#227, ADR 0015).
//
// A box in this user's own launchd or systemd domain runs as this user, so
// every run it starts, a fork's included, has this HOME. A system unit runs
// as the user it names: root, a login account (the operator, or anyone's)
// or a dedicated system account; only the last is a box user of its own.
// When doctor itself runs as such a user, it probes the other homes for what
// that user can reach.
func (r *doctorReport) checkBoxUsers(h boxHost) {
	agents, daemons := operatorUnits(h.home), systemUnits(h.systemDirs)
	if len(agents) == 0 && len(daemons) == 0 {
		return
	}
	r.section("box users")
	for _, unit := range agents {
		dir, _ := unitWorkdir(unit)
		leftovers := ""
		if h.goos == "darwin" {
			leftovers = ", and a process its run leaves outside its process group is not stopped (#237)"
		}
		r.warn("box %s: runs as you (%s), so every run it starts, a fork's included, has your HOME "+
			"and can read ~/.kube, ~/.aws, ~/.ssh and your keychain%s — move it to its own user: "+
			"%s (ADR 0015, 0017)", boxUnitName(unit), h.user, leftovers, ownUserFix(boxUnitName(unit), dir))
	}
	asBoxUser := false
	users := map[string][]string{}
	defer func() { r.checkSharedUsers(users) }()
	for _, unit := range daemons {
		name, runAs := boxUnitName(unit), unitUser(unit)
		if runAs == "" || runAs == "root" {
			r.warn("box %s: its system unit %s runs it as root — reinstall it with %s", name, unit, ownUserFix(name, unitDir(unit)))
			continue
		}
		uid, err := h.lookupUID(runAs)
		switch {
		case err != nil:
			r.note("box %s: runs as %s, which this machine's user database does not know (%v)", name, runAs, err)
			continue
		case uid == 0:
			r.warn("box %s: runs as %s, which is uid 0 (root) — reinstall it with %s", name, runAs, ownUserFix(name, unitDir(unit)))
			continue
		case uid >= firstLoginUID(h.goos):
			r.warn("box %s: runs as %s (uid %d), a login account, not a dedicated box user: its untrusted "+
				"runs share that account's HOME and keychain, and there is no sweep of what they leave "+
				"outside their process group (#237) — %s", name, runAs, uid, ownUserFix(name, unitDir(unit)))
			continue
		}
		users[runAs] = append(users[runAs], name)
		if runAs == h.user {
			asBoxUser = true
		}
		r.ok("box %s: runs as its own user %s (uid %d)", name, runAs, uid)
		r.checkBoxTools(name, runAs, uid, unit, len(agents) > 0)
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

// checkBoxTools reports the directories a box user runs tools from that
// another account owns, and so can replace. While boxes still run as that
// account (part-way through a migration), a fork of one of them can: it is
// how /opt/homebrew/bin, owned by the operator, reaches into the box user.
func (r *doctorReport) checkBoxTools(name, runAs string, uid int, unit string, operatorBoxes bool) {
	for _, dir := range unitTools(unit) {
		owner, err := ownerUID(dir)
		if err != nil || owner == 0 || owner == uid {
			continue
		}
		if operatorBoxes {
			r.warn("box %s: %s, where %s runs tools from, is owned by uid %d: while boxes still run as "+
				"that account, a fork there can replace what %s runs — migrate them all, or install the "+
				"tools root-owned", name, dir, runAs, owner, runAs)
			continue
		}
		r.note("box %s: %s, where %s runs tools from, is owned by uid %d, who can replace them", name, dir, runAs, owner)
	}
}

// ownUserFix is the install that moves box name to its own user,
// _kiln-<box> (ADR 0017): a user per box, never one shared with another.
func ownUserFix(name, dir string) string {
	cmd := "kiln box install --user auto"
	reason := "its own user, " + ownBoxUser(boxLabelPrefix+name)
	if own := ownBoxUser(boxLabelPrefix + name); !boxUserName.MatchString(own) {
		// auto would refuse this box: name a valid user by hand.
		short := strings.TrimRight(own[:min(len(own), 31)], "-_")
		cmd = "kiln box install --user " + short
		reason = "its own user; the box's name is too long for the automatic one"
	}
	if dir != "" {
		cmd += " --dir " + dir
	}
	return cmd + " (" + reason + ")"
}

// unitDir is the checkout a box unit works in, or "".
func unitDir(unit string) string {
	dir, _ := unitWorkdir(unit)
	return dir
}

// checkSharedUsers names the box users that run more than one box: each
// box's runs, a fork's included, can write the others' clones, ledgers and
// guard records, and a sweep after one stops the others' work (ADR 0017).
func (r *doctorReport) checkSharedUsers(users map[string][]string) {
	for _, user := range slices.Sorted(maps.Keys(users)) {
		boxes := users[user]
		if len(boxes) < 2 {
			continue
		}
		slices.Sort(boxes)
		r.warn("boxes %s share the user %s: each one's runs can write the others' clones, ledgers and guard "+
			"records (ADR 0017) — reinstall each on its own user: kiln box install --user auto",
			strings.Join(boxes, ", "), user)
	}
}
