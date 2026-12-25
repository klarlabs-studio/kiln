package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
	"go.klarlabs.de/kiln/internal/infrastructure/procsweep"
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
	// lookupAccount is the user database: what makes a name a box user of
	// its own, or not (#287).
	lookupAccount func(name string) (boxAccount, error)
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
		lookupUID: boxUserUID,
		lookupHome: func(n string) (string, error) {
			u, err := user.Lookup(n)
			if err != nil {
				return "", err
			}
			return u.HomeDir, nil
		},
		lookupAccount: boxAccountLookup(runtime.GOOS),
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
	units, _ := listSystemUnits(dirs)
	return units
}

// listSystemUnits is systemUnits, with the error of a directory that is
// there but cannot be listed: a caller deciding who else runs as a user
// refuses rather than take it as empty (review of #285).
func listSystemUnits(dirs []string) ([]string, error) {
	var units []string
	for _, dir := range dirs {
		if _, err := os.ReadDir(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return units, err
		}
		for _, ext := range []string{".plist", ".service"} {
			found, err := filepath.Glob(filepath.Join(dir, boxLabelPrefix+"*"+ext))
			if err != nil {
				return units, err
			}
			units = append(units, found...)
		}
	}
	return units, nil
}

var plistUserName = regexp.MustCompile(`<key>UserName</key>\s*<string>([^<]*)</string>`)

// unitUser is the user a system unit runs as, "" for root, or an error
// when the unit cannot be read: then which user it runs as is unknown, and
// never taken for root or for nobody (#287).
func unitUser(unit string) (string, error) {
	raw, err := os.ReadFile(unit) //nolint:gosec // a unit file kiln installed, found by its label
	if err != nil {
		return "", err
	}
	return unitUserIn(unit, raw), nil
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
	// Boxes by the uid they run as, whatever the name (#287): the
	// operator's own agents, a daemon as the operator, and two names of
	// one uid all share it.
	shared := sharedUIDs{}
	defer func() { r.checkSharedUsers(shared) }()
	opUID := -1
	if h.lookupUID != nil {
		if id, err := h.lookupUID(h.user); err == nil {
			opUID = id
		}
	}
	for _, unit := range agents {
		name := boxUnitName(unit)
		dir, _ := unitWorkdir(unit)
		shared.add(opUID, h.user, name, false)
		r.warn("box %s: runs as you (%s), so every run it starts, a fork's included, has your HOME "+
			"and can read ~/.kube, ~/.aws, ~/.ssh and your keychain%s — move it to its own user: "+
			"%s (ADR 0015, 0017)", name, h.user, leftBehind(h.goos, ", and"), ownUserFix(name, dir))
	}
	asBoxUser := false
	var ending []endingBox
	defer func() { r.checkEnding(ending, shared) }()
	for _, unit := range daemons {
		name := boxUnitName(unit)
		runAs, err := unitUser(unit)
		if err != nil {
			r.note("box %s: cannot read its system unit %s, so which user it runs as is unknown (%v)", name, unit, err)
			continue
		}
		if runAs == "" || runAs == "root" {
			shared.add(0, "root", name, false)
			r.warn("box %s: its system unit %s runs it as root — reinstall it with %s", name, unit, ownUserFix(name, unitDir(unit)))
			continue
		}
		uid, err := h.lookupUID(runAs)
		switch {
		case err != nil:
			r.note("box %s: runs as %s, which this machine's user database does not know (%v)", name, runAs, err)
			continue
		case uid == 0:
			shared.add(0, runAs, name, false)
			r.warn("box %s: runs as %s, which is uid 0 (root) — reinstall it with %s", name, runAs, ownUserFix(name, unitDir(unit)))
			continue
		case uid >= firstLoginUID(h.goos):
			shared.add(uid, runAs, name, false)
			r.warn("box %s: runs as %s (uid %d), a login account, not a dedicated box user: its untrusted "+
				"runs share that account's HOME and keychain%s — %s", name, runAs, uid, leftBehind(h.goos, ", and"), ownUserFix(name, unitDir(unit)))
			continue
		}
		env, _ := unitEnvironment(unit)
		shared.add(uid, runAs, name, env[sharedUserVar] == "1")
		if why := r.dedicated(h, runAs, uid); why != "" {
			r.warn("box %s: runs as %s (uid %d), which is not a box user of its own: %s — %s",
				name, runAs, uid, why, ownUserFix(name, unitDir(unit)))
			continue
		}
		if runAs == h.user {
			asBoxUser = true
		}
		r.ok("box %s: runs as its own user %s (uid %d)", name, runAs, uid)
		if h.goos == "darwin" && r.sweepMode(name, env) {
			ending = append(ending, endingBox{name: name, uid: uid})
		}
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

// endingBox is a box whose unit sets the sweep without a record to end.
type endingBox struct {
	name string
	uid  int
}

// sweepMode says what a macOS box's sweep without a record does, warns when
// end mode keeps its trusted runs out because an engine is pinned, and
// reports whether end mode is set.
func (r *doctorReport) sweepMode(name string, env map[string]string) bool {
	if procsweep.ParseUnrecorded(env[procsweep.UnrecordedVar]) != procsweep.EndUnrecorded {
		r.ok("box %s: its trusted starts' sweep without a record observes (logs what it would end, ends nothing; "+
			"%s=end in the unit ends it)", name, procsweep.UnrecordedVar)
		return false
	}
	r.ok("box %s: its trusted starts' sweep without a record ends what it finds (%s=end)", name, procsweep.UnrecordedVar)
	if e := env[containerguard.RecordVar]; e != "" && e != containerguard.NoEngine {
		r.warn("box %s: %s=end keeps its trusted runs out while a docker engine is pinned (%s): the engine's processes "+
			"cannot be told from a listener a run put on its socket — unset it (observe), or run the box without an engine",
			name, procsweep.UnrecordedVar, containerguard.RecordVar)
	}
	return true
}

// checkEnding warns about each box in end mode that shares its user with
// another box without the shared-user mark: it never sweeps without a
// record there, so end has no effect.
func (r *doctorReport) checkEnding(ending []endingBox, users sharedUIDs) {
	for _, e := range ending {
		b := users[e.uid]
		if b == nil || len(b.boxes) < 2 || !slices.Contains(b.unmarked, e.name) {
			continue
		}
		r.warn("box %s: %s=end has no effect: another box's unit runs as its user, so no sweep without a record runs there",
			e.name, procsweep.UnrecordedVar)
	}
}

// dedicated says why runAs is not a box user of its own, or "": what the
// install script checks, re-checked now (#287). An account that cannot be
// read is said so, never cleared.
func (r *doctorReport) dedicated(h boxHost, runAs string, uid int) string {
	if h.lookupAccount == nil {
		return ""
	}
	a, err := h.lookupAccount(runAs)
	if err != nil {
		return fmt.Sprintf("its account cannot be read (%v)", err)
	}
	services, err := otherServices(h.systemDirs, runAs)
	if err != nil {
		return fmt.Sprintf("whether it runs another service cannot be told: cannot read %v", err)
	}
	return notDedicated(a, uid, services)
}

// leftBehind is what happens to what a run leaves outside its process group
// on a box that is not swept, after sep; "" where that is not the case. On
// macOS nothing stops it (#237); on Linux Landlock confines the run itself,
// so there is no sweep to miss.
func leftBehind(goos, sep string) string {
	switch goos {
	case "darwin":
		return sep + " there is no sweep of what a run leaves outside its process group (#237)"
	case "linux":
		return sep + " Landlock, not a separate user, is all that confines them"
	}
	return ""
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
		cmd += " --dir " + shellWord(dir)
	}
	return cmd + " (" + reason + ")"
}

// shellWord is s as one word to paste into a shell: bare when it holds only
// characters no shell treats specially, single-quoted otherwise.
func shellWord(s string) string {
	if plainShellWord.MatchString(s) {
		return s
	}
	return sq(s)
}

var plainShellWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)

// unitDir is the checkout a box unit works in, or "".
func unitDir(unit string) string {
	dir, _ := unitWorkdir(unit)
	return dir
}

// sharedUIDs are the boxes on each uid, and the names that uid goes by.
type sharedUIDs map[int]*uidBoxes

type uidBoxes struct {
	names []string
	boxes []string
	// unmarked are the boxes whose unit does not say they share their
	// user on purpose (KILN_SHARED_USER=1, ADR 0017 amendment 1).
	unmarked []string
}

func (s sharedUIDs) add(uid int, user, box string, marked bool) {
	if uid < 0 {
		return
	}
	b := s[uid]
	if b == nil {
		b = &uidBoxes{}
		s[uid] = b
	}
	if !slices.Contains(b.names, user) {
		b.names = append(b.names, user)
	}
	b.boxes = append(b.boxes, box)
	if !marked {
		b.unmarked = append(b.unmarked, box)
	}
}

// checkSharedUsers names the uids that run more than one box: each box's
// runs, a fork's included, can write the others' clones, ledgers and guard
// records, and a sweep after one stops the others' work (ADR 0017).
func (r *doctorReport) checkSharedUsers(users sharedUIDs) {
	for _, uid := range slices.Sorted(maps.Keys(users)) {
		b := users[uid]
		if len(b.unmarked) < len(b.boxes) && len(b.names) == 1 {
			r.checkRunLock(b.names[0])
		}
		if len(b.boxes) < 2 {
			continue
		}
		slices.Sort(b.boxes)
		slices.Sort(b.names)
		if len(b.unmarked) == 0 && len(b.names) == 1 {
			r.ok("boxes %s share %s on purpose (uid %d, ADR 0017 amendment 1): within the group each one's runs can "+
				"write the others' clones, ledgers and guard records, and they share one warden key and one engine",
				strings.Join(b.boxes, ", "), b.names[0], uid)
			continue
		}
		r.warn("boxes %s share uid %d (%s): each one's runs can write the others' clones, ledgers and guard "+
			"records (ADR 0017) — reinstall each on its own user (kiln box install --user auto), or, to share "+
			"one on purpose, each with --share-user (ADR 0017 amendment 1)%s",
			strings.Join(b.boxes, ", "), uid, strings.Join(b.names, ", "), unmarkedNote(b))
	}
}

// unmarkedNote names the boxes of a shared uid whose unit lacks the mark,
// when some have it.
func unmarkedNote(b *uidBoxes) string {
	if len(b.unmarked) == len(b.boxes) {
		return ""
	}
	slices.Sort(b.unmarked)
	return fmt.Sprintf("; %s lack %s=1", strings.Join(b.unmarked, ", "), sharedUserVar)
}

// checkUserLock checks root's run lock file for user. A variable so a test
// can say what root left.
var checkUserLock = func(user string) error {
	return lock.CheckRootOwned(lock.SharedUserLockPath(user), 0)
}

// checkRunLock: a user a marked box runs as needs root's run lock, or its
// runs fail (ADR 0017 amendment 1).
func (r *doctorReport) checkRunLock(user string) {
	if err := checkUserLock(user); err != nil {
		r.fail("%s's run lock: %v — the boxes of %s fail every run until root makes it: run the move script "+
			"(kiln box install --user %s --share-user --script) again", user, err, user, user)
	}
}
