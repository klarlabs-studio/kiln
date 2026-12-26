package cli

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.klarlabs.de/kiln/internal/infrastructure/lock"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
)

// A box that runs as the operator gives every run, a fork's included, the
// operator's uid and HOME: ~/.kube, ~/.aws, ~/.config/gcloud, ~/.azure,
// ~/.ssh and the login keychain (#227). ADR 0015 moves each box to a
// dedicated system user whose home is its own and which cannot enter the
// operator's. Creating that user, closing the operator's home and starting a
// system daemon all need root, so `kiln box install --user` never does them:
// it writes them as a script for the owner to review and run as root.
//
// The script is written for a root shell that must not trust anything a
// user controls (review of #229): PATH is fixed and every command named
// absolutely; inside the box home every change is made as the box user and
// inside the operator's home as the operator, so a planted symlink only
// reaches what its planter could reach anyway; the old unit is stopped and
// the new one started as the last two steps, and a failure before that puts
// back everything it changed.

// boxUserOptions are what `kiln box install --user` was told and found.
type boxUserOptions struct {
	User         string
	BoxHome      string // default: /Users/<user> (macOS), /var/lib/<user> (Linux)
	Operator     string
	OperatorUID  int
	OperatorHome string
	// Every and BranchesOnly override the installed unit's, when set on the
	// command line.
	Every           time.Duration
	EverySet        bool
	BranchesOnly    bool
	BranchesOnlySet bool
	// WithoutDocker says the box needs no Docker engine; the preflight then
	// DockerHost is the engine the box user will start, pinned now: a
	// unix socket in its home, or the default socket (ADR 0017).
	DockerHost string
	// ShareUser joins a user other boxes run as, deliberately (ADR 0017
	// amendment 1); their units must carry KILN_SHARED_USER too.
	ShareUser bool
	// LeftEngineGone says the engine the box leaves is gone for good, so
	// it is not checked (checkLeftEngine); refused while it answers.
	LeftEngineGone bool
	// warns instead of refusing.
	WithoutDocker bool
}

// boxUserPlan is one box's move to its own user.
type boxUserPlan struct {
	opts    boxUserOptions
	goos    string
	boxHome string
	name    string
	src     string // the operator's checkout, left in place
	// leftEnv is the environment of the unit the box leaves: its engine
	// is checked before the script is written (checkLeftEngine).
	leftEnv map[string]string
	dest    string // the box user's copy
	daemon  *agent // the unit, rendered for the box user
	path    string // PATH without entries the box user cannot reach
	// pinsWardenKey: the installed box trusted warden keys, so the script
	// pins the box user's own ahead of them.
	pinsWardenKey bool
	// installs are credential files copied into the box home: [from, to].
	installs [][2]string
	// remoteURLs move the copy's remote to HTTPS: [remote, url], and
	// [remote, push url] in pushURLs.
	remoteURLs, pushURLs [][2]string
	// notes are what the plan changed or dropped, for the operator to read.
	notes []string
	// refused are settings naming a file in the operator's credential
	// directories, which stop the plan.
	refused []string
	// sharedSlots says the box takes kiln's shared build slots, which the
	// script makes: the unit named no KILN_SLOT_DIR of its own.
	sharedSlots bool
}

// slotGroup is the group every box user, and the operator, take the
// machine's build slots as (ADR 0017, change 2).
const slotGroup = "_kiln"

// sharedSlotDir is where boxes of different users take the machine's build
// slots in turn (ADR 0010, ADR 0017): root's, the _kiln group's, 2770.
func sharedSlotDir(goos string) string {
	if goos == "linux" {
		return "/var/lib/kiln/slots"
	}
	return "/Library/Kiln/slots"
}

// retryDir is where the operator's retry requests for boxes on their own
// users go (kiln retry, ADR 0018): the operator's, 0755, under ancestors
// only root can write, so no box user can put a request there.
func retryDir(goos string) string {
	if goos == "linux" {
		return "/var/lib/kiln/retry"
	}
	return "/Library/Kiln/retry"
}

var (
	boxUserName  = regexp.MustCompile(`^[_a-z][a-z0-9_-]{0,30}$`)
	operatorName = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]{0,63}$`)
	plainProgram = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
)

// credentialFileVars are carried settings whose value is a file the box
// needs to read.
var credentialFileVars = map[string]bool{
	"KILN_GITHUB_APP_KEY_FILE":   true,
	"KILN_COSIGN_KEY":            true,
	"KILN_COSIGN_SIGNING_CONFIG": true,
	"KILN_COSIGN_TRUSTED_ROOT":   true,
	"KILN_COSIGN_PUBLIC_KEY":     true,
	// The one kubeconfig a box opted into (#181), named twice in its unit.
	"KUBECONFIG":          true,
	execx.KubeconfigOptIn: true,
}

// autoBoxUser is `--user auto`: the box's own user (ADR 0017).
const autoBoxUser = "auto"

// ownBoxUser is the user a box runs as by itself, _kiln-<box> (ADR 0017): a
// user per box, so no box shares a uid with another.
func ownBoxUser(label string) string {
	return "_kiln-" + strings.ToLower(strings.TrimPrefix(label, boxLabelPrefix))
}

// boxesRunningAs are the other installed boxes whose system unit runs as
// user: those under that very name (same), each with whether its unit
// carries KILN_SHARED_USER=1, and one that runs as another name of the
// same uid (alias), which is never shared. The box labelled label itself,
// reinstalled, is not another. A unit it cannot read, or a directory it
// cannot list, is an error: which user that box runs as is unknown, and
// never taken for another (review of #285).
func boxesRunningAs(user, label string) (same []sharingBox, alias string, err error) {
	units, err := listSystemUnits(boxSystemUnitDirs)
	if err != nil {
		return nil, "", fmt.Errorf("cannot read the installed boxes' units: %w", err)
	}
	// The uid user goes by, when it exists: another name of that uid (a
	// second RecordName, a duplicate UniqueID) is the same user (review of
	// #289). A user not made yet gets a fresh uid from the script.
	uid, known := -1, false
	if id, err := boxUserUID(user); err == nil {
		uid, known = id, true
	}
	for _, unit := range units {
		name := boxUnitName(unit)
		if boxLabelPrefix+name == label {
			continue
		}
		runAs, err := unitUser(unit)
		if err != nil {
			return nil, "", fmt.Errorf("cannot read box %s's unit, so whether it runs as %s is unknown: %w", name, user, err)
		}
		if runAs == "" {
			runAs = "root"
		}
		if runAs == user {
			env, err := unitEnvironment(unit)
			if err != nil {
				return nil, "", fmt.Errorf("cannot read box %s's unit, so whether it shares %s is unknown: %w", name, user, err)
			}
			same = append(same, sharingBox{name: name, marked: env[sharedUserVar] == "1"})
			continue
		}
		if !known || alias != "" {
			continue
		}
		if other, err := boxUserUID(runAs); err == nil && other == uid {
			alias = fmt.Sprintf("%s (as %s, uid %d)", name, runAs, uid)
		}
	}
	return same, alias, nil
}

// sharedUserVar marks a unit whose user other boxes run as too, on
// purpose (ADR 0017 amendment 1). The unit is root's: no run sets it.
const sharedUserVar = "KILN_SHARED_USER"

// sharingBox is another box running as a user, and whether its unit says
// it shares that user on purpose.
type sharingBox struct {
	name   string
	marked bool
}

// checkSharedUser refuses a user other boxes run as, unless the operator
// chose to share it (share) beside boxes whose units say they share it
// too; another name of the same uid is refused whatever the flag.
func checkSharedUser(user, own string, share bool, same []sharingBox, alias string) error {
	if alias != "" {
		return fmt.Errorf("--user %s: %s already runs the box %s, another name of the same uid, which no box "+
			"shares (ADR 0017)", user, user, alias)
	}
	if len(same) == 0 {
		return nil
	}
	names := make([]string, 0, len(same))
	var unmarked []string
	for _, b := range same {
		names = append(names, b.name)
		if !b.marked {
			unmarked = append(unmarked, b.name)
		}
	}
	switch {
	case !share:
		return fmt.Errorf("--user %s: %s already runs the box %s; boxes share a user only on purpose (ADR 0017 "+
			"amendment 1): add --share-user to join it, or name this box's own user (--user auto for %s)",
			user, user, strings.Join(names, ", "), own)
	case len(unmarked) > 0:
		return fmt.Errorf("--user %s --share-user: the box %s runs as %s without %s=1, installed as that user's "+
			"only box; reinstall it with --share-user first", user, strings.Join(unmarked, ", "), user, sharedUserVar)
	}
	return nil
}

// printable refuses a value a script or a unit could be made to misread: a
// newline ends a heredoc or adds a systemd directive.
func printable(what, s string) error {
	for _, r := range s {
		if !unicode.IsPrint(r) || r == utf8.RuneError {
			return fmt.Errorf("%s %q holds a control or format character; kiln will not write it into a unit or a script", what, s)
		}
	}
	return nil
}

func newBoxUserPlan(a *agent, o boxUserOptions) (*boxUserPlan, error) {
	own := ownBoxUser(a.label)
	if o.User == autoBoxUser {
		if !boxUserName.MatchString(own) {
			return nil, fmt.Errorf("--user auto: the box's name makes %q, which is not a valid user name "+
				"(at most 31 characters: lower case, digits, _ or -); name its user with --user", own)
		}
		o.User = own
	}
	// Boxes share a user only on purpose (ADR 0017 and its amendment 1).
	same, alias, err := boxesRunningAs(o.User, a.label)
	if err != nil {
		return nil, fmt.Errorf("--user %s: %w", o.User, err)
	}
	if err := checkSharedUser(o.User, own, o.ShareUser, same, alias); err != nil {
		return nil, err
	}
	if !boxUserName.MatchString(o.User) || o.User == "root" || o.User == o.Operator {
		return nil, fmt.Errorf("--user %q: name a new, dedicated user (lower case, digits, _ or -; "+
			"not root and not you), the box's own: %s (--user auto, ADR 0017)", o.User, own)
	}
	if !operatorName.MatchString(o.Operator) {
		return nil, fmt.Errorf("cannot write a script for the user name %q", o.Operator)
	}
	if o.OperatorHome == "" || !filepath.IsAbs(o.OperatorHome) {
		return nil, fmt.Errorf("cannot tell your home directory (%q)", o.OperatorHome)
	}
	in, err := readInstalledUnit(a)
	if err != nil {
		return nil, err
	}
	// The program is read from a unit the operator's account can write.
	// Only a clean absolute path of plain characters reaches a unit root
	// installs: on Linux `ExecStart=+/tmp/evil` would run as root whatever
	// User= says, and a relative path means whatever directory the owner
	// runs the script from (second review of #229).
	if !plainProgram.MatchString(in.exe) || filepath.Clean(in.exe) != in.exe {
		return nil, fmt.Errorf("the installed box runs %q, not a clean absolute path of letters, digits, "+
			"'.', '_', '-' and '/': reinstall it with `kiln box install` from a kiln at such a path", in.exe)
	}
	if withinDir(in.exe, o.OperatorHome) {
		return nil, fmt.Errorf("the box runs the kiln binary %s, which is in your home: the box user cannot "+
			"enter it once it is closed. Install kiln outside it (Homebrew, /usr/local/bin), run "+
			"`kiln box install` once from there, then this again", in.exe)
	}
	boxHome := o.BoxHome
	if boxHome == "" {
		boxHome = "/Users/" + o.User
		if a.goos == "linux" {
			boxHome = "/var/lib/" + o.User
		}
	}
	if !filepath.IsAbs(boxHome) || filepath.Clean(boxHome) != boxHome || withinDir(boxHome, o.OperatorHome) {
		return nil, fmt.Errorf("--box-home %q must be a clean absolute path outside your home", boxHome)
	}

	p := &boxUserPlan{
		opts: o, goos: a.goos, boxHome: boxHome, name: filepath.Base(in.workdir), src: in.workdir,
	}
	p.dest = filepath.Join(boxHome, "boxes", p.name)

	daemon := *a
	daemon.repo, daemon.exe, daemon.every, daemon.branchesOnly = p.dest, in.exe, in.every, in.command == "poll"
	if o.EverySet && o.Every != daemon.every {
		p.notes = append(p.notes, fmt.Sprintf("--every %s replaces the installed box's %s", o.Every, daemon.every))
		daemon.every = o.Every
	}
	if o.BranchesOnlySet && o.BranchesOnly != daemon.branchesOnly {
		p.notes = append(p.notes, fmt.Sprintf("--branches-only=%t replaces the installed box's %t", o.BranchesOnly, daemon.branchesOnly))
		daemon.branchesOnly = o.BranchesOnly
	}
	p.leftEnv = in.env
	daemon.env = p.boxEnv(in.env)
	if len(p.refused) > 0 {
		return nil, fmt.Errorf("the installed box refers to your own credentials, which its user must never get: %s; "+
			"give the box a dedicated file outside these directories and reinstall it", strings.Join(p.refused, "; "))
	}
	// Decided as kiln reads the list: commas and spaces trust no key.
	if keys := splitKeys(daemon.env["KILN_TRUSTED_KEYS"]); len(keys) > 0 {
		daemon.env["KILN_TRUSTED_KEYS"] = withBoxWardenKey(strings.Join(keys, ","))
		p.pinsWardenKey = true
	} else {
		delete(daemon.env, "KILN_TRUSTED_KEYS")
	}
	daemon.env["KILN_BOX_LOG"] = boxLogPath(p.dest)
	pinBoxUserDocker(daemon.env, o.WithoutDocker)
	// Set here alone: the unit is root's, and no setting carries it over.
	delete(daemon.env, sharedUserVar)
	if o.ShareUser {
		daemon.env[sharedUserVar] = "1"
		if err := checkUserLock(o.User); err != nil {
			p.notes = append(p.notes, fmt.Sprintf("%s's run lock is not in place yet (%v): the script makes it, "+
				"and until it does every run of the user's boxes fails", o.User, err))
		}
	}
	if o.DockerHost != "" {
		if o.WithoutDocker {
			return nil, fmt.Errorf("--docker-host and --without-docker contradict each other")
		}
		if err := boxDockerHost(o.DockerHost, boxHome); err != nil {
			return nil, err
		}
		// The engine the box user will start, pinned now, before that user
		// exists: boot keeps trusted runs waiting while it does not answer.
		daemon.env["DOCKER_HOST"] = o.DockerHost
		daemon.env[containerguard.RecordVar] = o.DockerHost
	}
	if daemon.env["KILN_SLOT_DIR"] == "" {
		daemon.env["KILN_SLOT_DIR"] = sharedSlotDir(p.goos)
		p.sharedSlots = true
	}
	// The operator's retry requests (ADR 0018): always kiln's directory,
	// whatever the agent's unit said, since only it is made the operator's.
	daemon.env["KILN_RETRY_DIR"] = retryDir(p.goos)
	daemon.env["KILN_RETRY_UID"] = strconv.Itoa(o.OperatorUID)
	p.daemon = &daemon
	p.path = p.boxPath(in.path)

	for _, v := range []string{p.src, p.dest, p.boxHome, o.OperatorHome, daemon.exe, p.path} {
		if err := printable("path", v); err != nil {
			return nil, err
		}
	}
	for k, v := range daemon.env {
		if err := printable(k, v); err != nil {
			return nil, err
		}
	}
	for _, in := range p.installs {
		if err := printable("path", in[0]); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// boxEnv is the unit's environment for the box user: credential files under
// the operator's home are installed into the box home, per box and variable,
// and referred to there; anything else that points into the operator's home
// is dropped, since the box user cannot reach it.
func (p *boxUserPlan) boxEnv(installed map[string]string) map[string]string {
	env := map[string]string{"HOME": p.boxHome}
	for _, k := range slices.Sorted(maps.Keys(installed)) {
		v := installed[k]
		if k == "HOME" || k == "PATH" || k == "KILN_BOX_LOG" {
			continue
		}
		if !p.reachesOperatorHome(v) {
			env[k] = v
			continue
		}
		if credentialFileVars[k] && !strings.Contains(v, "://") && !strings.ContainsRune(v, os.PathListSeparator) {
			if why := operatorCredentialSource(v, p.opts.OperatorHome); why != "" {
				p.refused = append(p.refused, fmt.Sprintf("%s=%s %s", k, v, why))
				continue
			}
			// One copy per source file: KUBECONFIG and KILN_KUBECONFIG name
			// the same opted-in file and must keep naming the same one.
			to := ""
			for _, in := range p.installs {
				if in[0] == v {
					to = in[1]
				}
			}
			if to == "" {
				to = filepath.Join(p.boxHome, ".config", "kiln", p.name, k+"-"+filepath.Base(v))
				p.installs = append(p.installs, [2]string{v, to})
			}
			env[k] = to
			p.notes = append(p.notes, fmt.Sprintf("%s: %s is installed for the box user as %s", k, v, to))
			continue
		}
		why := "the box user cannot reach it"
		if k == "DOCKER_HOST" {
			why = "the box user must not use your Docker engine, which can mount your home into a " +
				"container; give it its own (colima or Lima started as the box user) and set " +
				"DOCKER_HOST to that socket in its unit"
		}
		p.notes = append(p.notes, fmt.Sprintf("dropped %s=%s: it is in your home, and %s", k, v, why))
	}
	return env
}

func (p *boxUserPlan) boxPath(path string) string {
	var kept []string
	for entry := range strings.SplitSeq(path, string(os.PathListSeparator)) {
		if entry == "" {
			continue
		}
		if !filepath.IsAbs(entry) {
			p.notes = append(p.notes, fmt.Sprintf("dropped %q from PATH: not an absolute directory", entry))
			continue
		}
		if withinDir(entry, p.opts.OperatorHome) {
			p.notes = append(p.notes, fmt.Sprintf("dropped %s from PATH: the box user cannot reach your "+
				"home, so install what is there system-wide or into %s", entry, p.boxHome))
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

func (p *boxUserPlan) reachesOperatorHome(v string) bool {
	v = strings.TrimPrefix(v, "unix://")
	for part := range strings.SplitSeq(v, string(os.PathListSeparator)) {
		if withinDir(part, p.opts.OperatorHome) {
			return true
		}
	}
	return false
}

// operatorCredentialSource says how path is one of the operator's own
// credentials, which a box user must never be given, or "" when it is not:
// anything in a credential directory the boundary check guards, by name or
// through a symlink, and any name or copy of ~/.kube/config (#181's rule).
func operatorCredentialSource(path, home string) string {
	if why := operatorKubeconfig(path, home); why != "" {
		return why
	}
	paths, homes := []string{path}, []string{home}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		paths = append(paths, r)
	}
	if r, err := filepath.EvalSymlinks(home); err == nil {
		homes = append(homes, r)
	}
	for _, rel := range credentialDirs {
		for _, h := range homes {
			for _, p := range paths {
				if withinDir(p, filepath.Join(h, rel)) {
					return "is in ~/" + rel
				}
			}
		}
	}
	return ""
}

// withinDir reports whether path is dir or inside it, lexically.
func withinDir(path, dir string) bool {
	if path == "" || dir == "" || !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// dockerSocket is the socket the box user's Docker engine must answer on,
// or "" when DOCKER_HOST is not a unix socket kiln can test for.
func (p *boxUserPlan) dockerSocket() string {
	host, ok := p.daemon.env["DOCKER_HOST"]
	if !ok || host == "" {
		return "/var/run/docker.sock"
	}
	if s, ok := strings.CutPrefix(host, "unix://"); ok {
		return s
	}
	return ""
}

// unitPath is where the box user's unit is installed.
func (p *boxUserPlan) unitPath() string {
	if p.goos == "linux" {
		return "/etc/systemd/system/" + p.daemon.label + ".service"
	}
	return "/Library/LaunchDaemons/" + p.daemon.label + ".plist"
}

// unit is the LaunchDaemon (macOS) or system service (Linux) the box runs
// under as its own user. It names no StandardOutPath or StandardOutput file:
// whatever the init system opens, it may open as root, and the checkout is
// the box user's, so kiln opens its own log (KILN_BOX_LOG) as that user,
// refusing a symlink.
func (p *boxUserPlan) unit() string {
	d := p.daemon
	u := xmlText(p.opts.User)
	if p.goos == "linux" {
		return fmt.Sprintf(`[Unit]
Description=kiln tick for %s

[Service]
Type=oneshot
User=%s
Group=%s
WorkingDirectory=%s
%s
%sExecStart=%s %s --once
ProtectHome=yes
PrivateTmp=yes
NoNewPrivileges=yes
`, systemdEscape(d.repo), p.opts.User, p.opts.User, systemdEscape(d.repo), systemdEnvironment("PATH", p.path), d.serviceEnv(),
			systemdEscape(d.exe), d.command())
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>UserName</key><string>%s</string>
  <key>GroupName</key><string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>%s</string>
    <string>--once</string>
  </array>
  <key>WorkingDirectory</key><string>%s</string>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>%s</string>%s</dict>
  <key>StartInterval</key><integer>%d</integer>
  <key>RunAtLoad</key><true/>
  <key>ProcessType</key><string>Standard</string>
</dict>
</plist>
`, xmlText(d.label), u, u, xmlText(d.exe), d.command(), xmlText(d.repo), xmlText(p.path), d.plistEnv(),
		int(d.every.Seconds()))
}

// boxWardenKeyMark stands in the unit for the box user's own warden key
// until the script reads it (ADR 0017).
const boxWardenKeyMark = "@KILN_BOX_WARDEN_KEY@"

// withBoxWardenKey is the unit's KILN_TRUSTED_KEYS for a box that already
// trusted keys: the box user's own warden key, which the script reads once
// warden has made it, ahead of those keys. Which of them stay is the
// owner's: remove one from the installed unit before generating to drop
// it. A box that trusted none gets none: it never skipped a gate on a
// note, and on macOS an approved fork run can read the box user's key
// store (threat model B2-I2), so pinning that key would start it.
func withBoxWardenKey(carried string) string {
	return boxWardenKeyMark + "," + carried
}

// sq quotes s for sh.
func sq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// credentialDirs are what a box must not reach in another user's home
// (#227), relative to that home.
var credentialDirs = []string{".kube", ".aws", ".config/gcloud", ".azure", ".ssh", ".config/gh", "Library/Keychains"}

// tools are the absolute paths the root script runs, per platform. Nothing
// is looked up on PATH.
type tools struct {
	test, cat, mv, mkdir, chmod, chown, tar, find, git, ls, id, date, mktemp, install,
	rm, rmdir, sh, grep, sed, dirname, statMode, statOwner, permAny, asUser, sha256 string
}

var darwinTools = tools{
	test: "/bin/test", cat: "/bin/cat", mv: "/bin/mv", mkdir: "/bin/mkdir", chmod: "/bin/chmod",
	chown: "/usr/sbin/chown", tar: "/usr/bin/tar", find: "/usr/bin/find", git: "/usr/bin/git", ls: "/bin/ls",
	id: "/usr/bin/id", date: "/bin/date", mktemp: "/usr/bin/mktemp", install: "/usr/bin/install", rm: "/bin/rm",
	rmdir: "/bin/rmdir", sh: "/bin/sh", grep: "/usr/bin/grep", sed: "/usr/bin/sed", dirname: "/usr/bin/dirname",
	statMode: "/usr/bin/stat -f %Mp%Lp", statOwner: "/usr/bin/stat -f %u", permAny: "+0022",
	asUser: "/usr/bin/sudo -n -H -u", sha256: "/usr/bin/shasum -a 256",
}

var linuxTools = tools{
	test: "/usr/bin/test", cat: "/bin/cat", mv: "/bin/mv", mkdir: "/bin/mkdir", chmod: "/bin/chmod",
	chown: "/bin/chown", tar: "/bin/tar", find: "/usr/bin/find", git: "/usr/bin/git", ls: "/bin/ls",
	id: "/usr/bin/id", date: "/bin/date", mktemp: "/bin/mktemp", install: "/usr/bin/install", rm: "/bin/rm",
	rmdir: "/bin/rmdir", sh: "/bin/sh", grep: "/bin/grep", sed: "/bin/sed", dirname: "/usr/bin/dirname",
	statMode: "/usr/bin/stat -c %a", statOwner: "/usr/bin/stat -c %u", permAny: "/0022",
	asUser: "/sbin/runuser -u", sha256: "/usr/bin/sha256sum",
}

// script is the migration ADR 0015 describes, for the owner to review and
// run as root.
func (p *boxUserPlan) script() string {
	t := darwinTools
	if p.goos == "linux" {
		t = linuxTools
	}
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	agentUnit := filepath.Join(p.opts.OperatorHome, "Library", "LaunchAgents", p.daemon.label+".plist")
	if p.goos == "linux" {
		agentUnit = filepath.Join(p.opts.OperatorHome, ".config", "systemd", "user", p.daemon.label+".timer")
	}

	w("#!/bin/sh\n")
	w("# Generated by `kiln box install --user %s` for the box %s.\n", p.opts.User, p.daemon.label)
	w("# Nothing has been changed yet. Copy it where only root can write, review every\n")
	w("# line of that copy, then run it as root:\n")
	w("#   sudo /usr/bin/install -m 600 -o root <this file> <root-only path>; sudo /bin/sh <root-only path>\n")
	w("# What and why: docs/adr/0015-boxes-run-as-their-own-user.md.\n")
	w("# Root changes only the box user's record, the box home directory itself, your\n")
	w("# home directory's mode and the new unit. Inside the box home everything is done\n")
	w("# as the box user, inside your home as you. Nothing of yours is deleted, and a\n")
	w("# failure before the box starts as the box user puts back what was changed.\n")
	w("set -eu\n")
	w("PATH=/usr/bin:/bin:/usr/sbin:/sbin\n")
	w("export PATH\n")
	w("umask 022\n\n")

	share := "0"
	if p.opts.ShareUser {
		share = "1"
	}
	w("SHARE_USER=%s\n", share)
	w("BOX_USER=%s\nBOX_HOME=%s\nOPERATOR=%s\nOPERATOR_UID=%s\nOPERATOR_HOME=%s\n",
		sq(p.opts.User), sq(p.boxHome), sq(p.opts.Operator), sq(strconv.Itoa(p.opts.OperatorUID)), sq(p.opts.OperatorHome))
	w("NAME=%s\nSRC=%s\nDEST=%s\nLABEL=%s\nEXE=%s\n", sq(p.name), sq(p.src), sq(p.dest), sq(p.daemon.label), sq(p.daemon.exe))
	w("AGENT_UNIT=%s\nDAEMON_UNIT=%s\n", sq(agentUnit), sq(p.unitPath()))
	// Renamed units are parked outside the init system's directories, so
	// that neither launchd nor systemd can ever load one again.
	if p.goos == "linux" {
		w("AGENT_ASIDE=%s\nDAEMON_ASIDE='/etc/kiln-migrated'\n", sq(filepath.Join(p.opts.OperatorHome, ".config", "kiln-migrated")))
	} else {
		w("AGENT_ASIDE=%s\nDAEMON_ASIDE='/Library/kiln-migrated'\n", sq(filepath.Join(p.opts.OperatorHome, "Library", "kiln-migrated")))
	}
	if p.goos == "linux" {
		w("AGENT_SERVICE=%s\nDAEMON_TIMER=%s\n", sq(strings.TrimSuffix(agentUnit, ".timer")+".service"),
			sq(strings.TrimSuffix(p.unitPath(), ".service")+".timer"))
	}
	w("BOX_PATH=%s\n", sq(p.path))
	w("APP_ID=%s\nAPP_KEY=%s\nDOCKER_SOCKET=%s\nSLOT_DIR=%s\nRETRY_DIR=%s\n\n",
		sq(p.daemon.env["KILN_GITHUB_APP_ID"]), sq(p.daemon.env["KILN_GITHUB_APP_KEY_FILE"]), sq(p.dockerSocket()),
		sq(p.daemon.env["KILN_SLOT_DIR"]), sq(p.daemon.env["KILN_RETRY_DIR"]))

	w("die() { echo \"kiln migrate: $*\" >&2; exit 1; }\n")
	w("warn() { echo \"kiln migrate: WARNING: $*\" >&2; }\n")
	w("as_box() { %s \"$BOX_USER\" -- \"$@\"; }\n", t.asUser)
	w("as_operator() { %s \"$OPERATOR\" -- \"$@\"; }\n\n", t.asUser)
	w("STAMP=$(%s +%%Y%%m%%d%%H%%M%%S)\n", t.date)
	if p.goos == "linux" {
		w("MIGRATED=\"$AGENT_ASIDE/$LABEL.timer.migrated-$STAMP\"\n")
		w("MIGRATED_SERVICE=\"$AGENT_ASIDE/$LABEL.service.migrated-$STAMP\"\n")
	} else {
		w("MIGRATED=\"$AGENT_ASIDE/$LABEL.plist.migrated-$STAMP\"\n")
	}
	w("HOME_MODE=''\nHOME_CLOSED=0\nINSTALLED=0\nMOVED=0\nSTOPPED=0\nKILN_TMP=''\n\n")
	p.rollback(w, t)
	w("trap rollback EXIT\n")
	w("trap 'exit 130' INT TERM HUP\n\n")

	w("[ \"$(%s -u)\" = 0 ] || die \"run this as root, after reviewing it: sudo /bin/sh <this file>\"\n", t.id)
	w("KILN_TMP=$(%s -d /tmp/kiln-migrate.XXXXXX)\n\n", t.mktemp)

	p.uniqueUserStep(w, t)
	if p.goos == "linux" {
		p.linuxUser(w, t)
	} else {
		p.darwinUser(w, t)
	}
	p.boxHomeSteps(w, t)
	if p.sharedSlots {
		p.slotSteps(w, t)
	}
	if p.opts.ShareUser {
		p.userLockSteps(w, t)
	}
	p.retrySteps(w, t)
	p.closeHomeSteps(w, t)
	p.boundarySteps(w, t)
	p.credentialSteps(w, t)
	p.checkoutSteps(w, t)
	if p.pinsWardenKey {
		p.wardenKeySteps(w, t)
	} else {
		w("# 6b. The installed box trusted no warden key (KILN_TRUSTED_KEYS), so it never\n")
		w("#     skipped a gate on a note; it pins none now either.\n")
		w("echo \"kiln migrate: the box trusted no warden key, so $BOX_USER's own is not pinned: it re-proves every commit, as before\"\n\n")
	}
	p.unitSteps(w, t)
	p.preflightSteps(w, t)
	p.cutOverSteps(w)
	return b.String()
}

// rollback puts back what the script changed, on any failure: the old unit
// moved back and started, the new unit moved aside, and the home's mode as
// it was. The box user and its home stay: they hold nothing of yours.
func (p *boxUserPlan) rollback(w func(string, ...any), t tools) {
	w("rollback() {\n")
	w("  rc=$?\n")
	w("  trap - EXIT\n")
	w("  if [ \"$rc\" != 0 ]; then\n")
	w("    echo \"kiln migrate: failed (exit $rc); putting back what was changed\" >&2\n")
	w("    if [ \"$INSTALLED\" = 1 ]; then\n")
	if p.goos == "linux" {
		w("      /bin/systemctl disable --now \"$LABEL.timer\" 2>/dev/null || true\n")
		w("      if [ -e \"$DAEMON_UNIT\" ]; then %s \"$DAEMON_UNIT\" \"$DAEMON_ASIDE/$LABEL.service.failed-$STAMP\" || echo \"kiln migrate: move $DAEMON_UNIT aside by hand\" >&2; fi\n", t.mv)
		w("      if [ -e \"$DAEMON_TIMER\" ]; then %s \"$DAEMON_TIMER\" \"$DAEMON_ASIDE/$LABEL.timer.failed-$STAMP\" || echo \"kiln migrate: move $DAEMON_TIMER aside by hand\" >&2; fi\n", t.mv)
		w("      /bin/systemctl daemon-reload || true\n")
	} else {
		w("      /bin/launchctl bootout \"system/$LABEL\" 2>/dev/null || true\n")
		w("      if [ -e \"$DAEMON_UNIT\" ]; then %s \"$DAEMON_UNIT\" \"$DAEMON_ASIDE/$LABEL.plist.failed-$STAMP\" || echo \"kiln migrate: move $DAEMON_UNIT aside by hand\" >&2; fi\n", t.mv)
	}
	w("    fi\n")
	w("    if [ \"$MOVED\" = 1 ]; then\n")
	w("      as_operator %s \"$MIGRATED\" \"$AGENT_UNIT\" || echo \"kiln migrate: move $MIGRATED back to $AGENT_UNIT by hand\" >&2\n", t.mv)
	if p.goos == "linux" {
		w("      as_operator %s \"$MIGRATED_SERVICE\" \"$AGENT_SERVICE\" || echo \"kiln migrate: move $MIGRATED_SERVICE back by hand\" >&2\n", t.mv)
	}
	w("    fi\n")
	w("    if [ \"$STOPPED\" = 1 ]; then\n")
	if p.goos == "linux" {
		w("      /bin/systemctl --machine=\"$OPERATOR@\" --user daemon-reload || true\n")
		w("      /bin/systemctl --machine=\"$OPERATOR@\" --user enable --now \"$LABEL.timer\" || echo \"kiln migrate: start $LABEL.timer as $OPERATOR by hand\" >&2\n")
	} else {
		w("      /bin/launchctl bootstrap \"gui/$OPERATOR_UID\" \"$AGENT_UNIT\" || echo \"kiln migrate: load $AGENT_UNIT by hand\" >&2\n")
	}
	w("    fi\n")
	w("    if [ \"$HOME_CLOSED\" = 1 ]; then\n")
	w("      %s \"$HOME_MODE\" \"$OPERATOR_HOME\" || echo \"kiln migrate: put $OPERATOR_HOME back to mode $HOME_MODE by hand\" >&2\n", t.chmod)
	w("    fi\n")
	w("  fi\n")
	w("  if [ -n \"$KILN_TMP\" ]; then %s -f \"$KILN_TMP/warden.d/warden\"; %s \"$KILN_TMP/warden.d\" 2>/dev/null || true; "+
		"%s -f \"$KILN_TMP\"/*; %s \"$KILN_TMP\" || true; fi\n", t.rm, t.rmdir, t.rm, t.rmdir)
	w("  exit \"$rc\"\n")
	w("}\n")
}

// uniqueUserStep refuses a box user another box's unit already runs as, as
// root sees the units when the script runs (ADR 0017, review of #285): kiln
// checked when it wrote the script, which is not when it runs.
func (p *boxUserPlan) uniqueUserStep(w func(string, ...any), t tools) {
	w("# 0. No two boxes share a uid (ADR 0017): another box whose unit runs as\n")
	w("#    $BOX_USER refuses this script, unless the box shares its user on purpose\n")
	w("#    (SHARE_USER=1, ADR 0017 amendment 1) and that unit says it does too\n")
	w("#    (KILN_SHARED_USER=1); another name of its uid always refuses; so does\n")
	w("#    a unit that cannot be read or parsed.\n")
	// -- before every name: one with a leading dash is never an option
	// (#293 review).
	w("BOX_UID=$(%s -u -- \"$BOX_USER\" 2>/dev/null || true)\n", t.id)
	w("for f in \"$(%s \"$DAEMON_UNIT\")\"/%s*; do\n", t.dirname, boxLabelPrefix)
	w("  [ -e \"$f\" ] || [ -L \"$f\" ] || continue\n")
	w("  [ \"$f\" != \"$DAEMON_UNIT\" ] || continue\n")
	if p.goos == "linux" {
		w("  [ -f \"$f\" ] && [ -r \"$f\" ] || die \"cannot read $f: whether it runs as $BOX_USER is unknown\"\n")
		w("  u=$(%s -n 's/^[[:space:]]*User=[[:space:]]*//p' \"$f\" | %s -n '$p')\n", t.sed, t.sed)
	} else {
		w("  /usr/bin/plutil -lint -s \"$f\" >/dev/null 2>&1 || die \"cannot parse $f: whether it runs as $BOX_USER is unknown\"\n")
		// lint accepts a bare-text (OpenStep) string: a launchd unit is a
		// dictionary with a Label (#293 review).
		w("  /usr/bin/plutil -extract Label raw -o - \"$f\" >/dev/null 2>&1 || die \"$f is not a launchd plist (no Label): whether it runs as $BOX_USER is unknown\"\n")
		w("  u=$(/usr/bin/plutil -extract UserName raw -o - \"$f\" 2>/dev/null || true)\n")
	}
	w("  [ -n \"$u\" ] || u=root\n")
	if p.goos == "linux" {
		w("  m=$(%s -n 's/^[[:space:]]*Environment=\"KILN_SHARED_USER=\\(.*\\)\"[[:space:]]*$/\\1/p' \"$f\" | %s -n '$p')\n", t.sed, t.sed)
	} else {
		w("  m=$(/usr/bin/plutil -extract EnvironmentVariables.KILN_SHARED_USER raw -o - \"$f\" 2>/dev/null || true)\n")
	}
	w("  if [ \"$u\" = \"$BOX_USER\" ]; then\n")
	w("    [ \"$SHARE_USER\" = 1 ] || die \"$f already runs as $BOX_USER: boxes share a user only on purpose (ADR 0017 amendment 1); generate this script with --share-user, or name this box's own user\"\n")
	w("    [ \"$m\" = 1 ] || die \"$f runs as $BOX_USER without KILN_SHARED_USER=1, as that user's only box: reinstall it with --share-user first\"\n")
	w("    continue\n")
	w("  fi\n")
	w("  if [ -n \"$BOX_UID\" ] && [ \"$(%s -u -- \"$u\" 2>/dev/null || true)\" = \"$BOX_UID\" ]; then\n", t.id)
	w("    die \"$f runs as $u, uid $BOX_UID, which is $BOX_USER's: no two boxes share a uid (ADR 0017)\"\n")
	w("  fi\n")
	w("done\n\n")
}

func (p *boxUserPlan) darwinUser(w func(string, ...any), _ tools) {
	w("# 1. The box user and its own group: a free id below 500, no shell, no password,\n")
	w("#    hidden. An existing user must already be exactly that; it is never changed.\n")
	w("if /usr/bin/dscl . -read \"/Users/$BOX_USER\" >/dev/null 2>&1; then\n")
	w("  uid=$(/usr/bin/dscl . -read \"/Users/$BOX_USER\" UniqueID | /usr/bin/sed -n 's/^UniqueID: //p')\n")
	w("  shell=$(/usr/bin/dscl . -read \"/Users/$BOX_USER\" UserShell | /usr/bin/sed -n 's/^UserShell: //p')\n")
	w("  bhome=$(/usr/bin/dscl . -read \"/Users/$BOX_USER\" NFSHomeDirectory | /usr/bin/sed -n 's/^NFSHomeDirectory: //p')\n")
	w("  [ \"$uid\" -ge 400 ] 2>/dev/null && [ \"$uid\" -lt 500 ] || die \"$BOX_USER exists with uid $uid, not a hidden system id (400-499); this script does not change an existing user\"\n")
	w("  [ \"$shell\" = /usr/bin/false ] || die \"$BOX_USER exists with shell $shell, not /usr/bin/false; this script does not change an existing user\"\n")
	w("  [ \"$bhome\" = \"$BOX_HOME\" ] || die \"$BOX_USER exists with home $bhome, not $BOX_HOME; this script does not change an existing user\"\n")
	w("  pgid=$(/usr/bin/dscl . -read \"/Users/$BOX_USER\" PrimaryGroupID | /usr/bin/sed -n 's/^PrimaryGroupID: //p')\n")
	w("  ggid=$(/usr/bin/dscl . -read \"/Groups/$BOX_USER\" PrimaryGroupID 2>/dev/null | /usr/bin/sed -n 's/^PrimaryGroupID: //p')\n")
	w("  [ -n \"$ggid\" ] && [ \"$pgid\" = \"$ggid\" ] || die \"$BOX_USER exists with primary group $pgid, not its own group $BOX_USER; this script does not change an existing user\"\n")
	w("  if /usr/sbin/dseditgroup -o checkmember -m \"$BOX_USER\" admin >/dev/null 2>&1; then die \"$BOX_USER is an administrator\"; fi\n")
	w("  if /usr/sbin/dseditgroup -o checkmember -m \"$BOX_USER\" wheel >/dev/null 2>&1; then die \"$BOX_USER is in wheel\"; fi\n")
	w("elif /usr/bin/dscl . -read \"/Groups/$BOX_USER\" >/dev/null 2>&1; then\n")
	w("  die \"a group $BOX_USER exists without the user; this script never changes an existing group's id: resolve it by hand\"\n")
	w("else\n")
	w("  id=400\n")
	w("  while /usr/bin/dscl . -search /Users UniqueID \"$id\" | /usr/bin/grep -q . || /usr/bin/dscl . -search /Groups PrimaryGroupID \"$id\" | /usr/bin/grep -q .; do\n")
	w("    id=$(/bin/expr \"$id\" + 1)\n")
	w("    [ \"$id\" -lt 500 ] || die \"no free id below 500\"\n")
	w("  done\n")
	for _, kv := range [][2]string{{"PrimaryGroupID", `"$id"`}, {"RealName", `"Kiln box"`}, {"Password", `'*'`}} {
		if kv[0] == "PrimaryGroupID" {
			w("  /usr/bin/dscl . -create \"/Groups/$BOX_USER\"\n")
		}
		w("  /usr/bin/dscl . -create \"/Groups/$BOX_USER\" %s %s\n", kv[0], kv[1])
	}
	w("  /usr/bin/dscl . -create \"/Users/$BOX_USER\"\n")
	for _, kv := range [][2]string{
		{"UniqueID", `"$id"`}, {"PrimaryGroupID", `"$id"`}, {"UserShell", "/usr/bin/false"},
		{"NFSHomeDirectory", `"$BOX_HOME"`}, {"RealName", `"Kiln box"`}, {"Password", `'*'`}, {"IsHidden", "1"},
	} {
		w("  /usr/bin/dscl . -create \"/Users/$BOX_USER\" %s %s\n", kv[0], kv[1])
	}
	w("fi\n\n")
}

func (p *boxUserPlan) linuxUser(w func(string, ...any), t tools) {
	w("# 1. The box user and its own group: a system user, no shell, no password. An\n")
	w("#    existing user must already be exactly that; it is never changed.\n")
	w("if /usr/bin/getent passwd \"$BOX_USER\" >/dev/null; then\n")
	w("  entry=$(/usr/bin/getent passwd \"$BOX_USER\")\n")
	w("  uid=$(echo \"$entry\" | /usr/bin/cut -d: -f3)\n")
	w("  bhome=$(echo \"$entry\" | /usr/bin/cut -d: -f6)\n")
	w("  shell=$(echo \"$entry\" | /usr/bin/cut -d: -f7)\n")
	w("  [ \"$uid\" -gt 0 ] 2>/dev/null && [ \"$uid\" -lt 1000 ] || die \"$BOX_USER exists with uid $uid, not a system id (below 1000); this script does not change an existing user\"\n")
	w("  [ \"$shell\" = /usr/sbin/nologin ] || [ \"$shell\" = /sbin/nologin ] || [ \"$shell\" = /usr/bin/false ] || [ \"$shell\" = /bin/false ] || die \"$BOX_USER exists with shell $shell, not nologin; this script does not change an existing user\"\n")
	w("  [ \"$bhome\" = \"$BOX_HOME\" ] || die \"$BOX_USER exists with home $bhome, not $BOX_HOME; this script does not change an existing user\"\n")
	w("  if %s -nG \"$BOX_USER\" | %s -Eqw 'sudo|wheel|admin|docker|lxd|disk'; then die \"$BOX_USER is in an administrators' or root-equivalent group (sudo, wheel, admin, docker, lxd, disk)\"; fi\n", t.id, t.grep)
	w("elif /usr/bin/getent group \"$BOX_USER\" >/dev/null; then\n")
	w("  die \"a group $BOX_USER exists without the user; this script never changes an existing group's id: resolve it by hand\"\n")
	w("else\n")
	w("  /usr/sbin/useradd --system --user-group --home-dir \"$BOX_HOME\" --no-create-home --shell /usr/sbin/nologin --comment \"Kiln box\" \"$BOX_USER\"\n")
	w("fi\n\n")
}

func (p *boxUserPlan) boxHomeSteps(w func(string, ...any), t tools) {
	w("# 2. The box home. Root makes the directory itself, under ancestors only root can\n")
	w("#    write, up to /; everything inside it is made by the box user.\n")
	w("d=$(%s \"$BOX_HOME\")\n", t.dirname)
	w("while :; do\n")
	w("  [ ! -L \"$d\" ] || die \"$d, above the box home, is a symlink\"\n")
	w("  [ \"$(%s \"$d\")\" = 0 ] || die \"$d, above the box home, is not owned by root\"\n", t.statOwner)
	w("  if [ -n \"$(%s \"$d\" -maxdepth 0 -perm %s)\" ]; then die \"$d, above the box home, is writable by others\"; fi\n", t.find, t.permAny)
	w("  [ \"$d\" = / ] && break\n")
	w("  d=$(%s \"$d\")\n", t.dirname)
	w("done\n")
	w("[ ! -L \"$BOX_HOME\" ] || die \"$BOX_HOME is a symlink\"\n")
	w("if [ ! -d \"$BOX_HOME\" ]; then %s -m 750 \"$BOX_HOME\"; fi\n", t.mkdir)
	w("%s -h \"$BOX_USER:$BOX_USER\" \"$BOX_HOME\"\n", t.chown)
	w("%s 750 \"$BOX_HOME\"\n", t.chmod)
	w("as_box %s -p -m 750 \"$BOX_HOME/boxes\"\n", t.mkdir)
	w("as_box %s -p -m 700 \"$BOX_HOME/.config/kiln/$NAME\"\n", t.mkdir)
	w("as_box %s 700 \"$BOX_HOME/.config\" \"$BOX_HOME/.config/kiln\" \"$BOX_HOME/.config/kiln/$NAME\"\n", t.chmod)
	if p.goos == "linux" {
		w("/usr/sbin/usermod -a -G \"$BOX_USER\" \"$OPERATOR\"\n\n")
	} else {
		w("/usr/sbin/dseditgroup -o edit -a \"$OPERATOR\" -t user \"$BOX_USER\"\n\n")
	}
}

// retrySteps make the operator's retry directory (ADR 0018): the
// operator's, 0755, so the box reads requests and only the operator writes
// them. Every ancestor must be root's and not writable by others, so no box
// user can plant the name; the box itself never creates it.
func (p *boxUserPlan) retrySteps(w func(string, ...any), t tools) {
	w("# 2c. The operator's retry requests (kiln retry, ADR 0018): $OPERATOR's directory, 0755.\n")
	w("d=$(%s \"$RETRY_DIR\")\n", t.dirname)
	w("while :; do\n")
	w("  [ ! -L \"$d\" ] || die \"$d, above the retry requests, is a symlink\"\n")
	w("  if [ -d \"$d\" ]; then\n")
	w("    [ \"$(%s \"$d\")\" = 0 ] || die \"$d, above the retry requests, is not owned by root\"\n", t.statOwner)
	w("    if [ -n \"$(%s \"$d\" -maxdepth 0 -perm %s)\" ]; then die \"$d, above the retry requests, is writable by others\"; fi\n", t.find, t.permAny)
	w("  fi\n")
	w("  [ \"$d\" = / ] && break\n")
	w("  d=$(%s \"$d\")\n", t.dirname)
	w("done\n")
	w("%s -p -m 755 \"$(%s \"$RETRY_DIR\")\"\n", t.mkdir, t.dirname)
	w("[ ! -L \"$RETRY_DIR\" ] || die \"$RETRY_DIR is a symlink\"\n")
	w("if [ ! -d \"$RETRY_DIR\" ]; then %s -m 700 \"$RETRY_DIR\"; fi\n", t.mkdir)
	w("%s \"$OPERATOR\" \"$RETRY_DIR\"\n", t.chown)
	w("%s 755 \"$RETRY_DIR\"\n\n", t.chmod)
}

// slotSteps make the shared build slots (ADR 0017, change 2): the _kiln
// group, with the box user and the operator in it (boxes still running as
// the operator take the same slots), and root's directory for the group,
// 2770, under ancestors only root can write. A _kiln user stops the script:
// the group would be that user's own, and every box user would join it.
func (p *boxUserPlan) slotSteps(w func(string, ...any), t tools) {
	w("# 2b. The shared build slots (ADR 0017): group %s, root's directory 3770 (sticky), so every\n", slotGroup)
	w("#     box user and you take the machine's slots in turn.\n")
	if p.goos == "linux" {
		w("if /usr/bin/getent passwd %s >/dev/null; then die \"%s is a user: the shared slots' group would be its own; resolve it by hand\"; fi\n", slotGroup, slotGroup)
		w("/usr/bin/getent group %s >/dev/null || /usr/sbin/groupadd --system %s\n", slotGroup, slotGroup)
		w("/usr/sbin/usermod -a -G %s \"$BOX_USER\"\n", slotGroup)
		w("/usr/sbin/usermod -a -G %s \"$OPERATOR\"\n", slotGroup)
	} else {
		w("if /usr/bin/dscl . -read /Users/%s >/dev/null 2>&1; then die \"%s is a user: the shared slots' group would be its own; resolve it by hand\"; fi\n", slotGroup, slotGroup)
		w("if ! /usr/bin/dscl . -read /Groups/%s >/dev/null 2>&1; then\n", slotGroup)
		w("  gid=400\n")
		w("  while /usr/bin/dscl . -search /Groups PrimaryGroupID \"$gid\" | /usr/bin/grep -q . || /usr/bin/dscl . -search /Users UniqueID \"$gid\" | /usr/bin/grep -q .; do\n")
		w("    gid=$(/bin/expr \"$gid\" + 1)\n")
		w("    [ \"$gid\" -lt 500 ] || die \"no free id below 500 for the group %s\"\n", slotGroup)
		w("  done\n")
		w("  /usr/bin/dscl . -create /Groups/%s\n", slotGroup)
		w("  /usr/bin/dscl . -create /Groups/%s PrimaryGroupID \"$gid\"\n", slotGroup)
		w("  /usr/bin/dscl . -create /Groups/%s RealName \"Kiln build slots\"\n", slotGroup)
		w("fi\n")
		w("/usr/sbin/dseditgroup -o edit -a \"$BOX_USER\" -t user %s\n", slotGroup)
		w("/usr/sbin/dseditgroup -o edit -a \"$OPERATOR\" -t user %s\n", slotGroup)
	}
	w("d=$(%s \"$SLOT_DIR\")\n", t.dirname)
	w("while :; do\n")
	w("  [ ! -L \"$d\" ] || die \"$d, above the shared slots, is a symlink\"\n")
	w("  if [ -d \"$d\" ]; then\n")
	w("    [ \"$(%s \"$d\")\" = 0 ] || die \"$d, above the shared slots, is not owned by root\"\n", t.statOwner)
	w("    if [ -n \"$(%s \"$d\" -maxdepth 0 -perm %s)\" ]; then die \"$d, above the shared slots, is writable by others\"; fi\n", t.find, t.permAny)
	w("  fi\n")
	w("  [ \"$d\" = / ] && break\n")
	w("  d=$(%s \"$d\")\n", t.dirname)
	w("done\n")
	w("[ ! -L \"$SLOT_DIR\" ] || die \"$SLOT_DIR is a symlink\"\n")
	w("%s -p -m 755 \"$(%s \"$SLOT_DIR\")\"\n", t.mkdir, t.dirname)
	w("if [ ! -d \"$SLOT_DIR\" ]; then %s -m 3770 \"$SLOT_DIR\"; fi\n", t.mkdir)
	w("%s root:%s \"$SLOT_DIR\"\n", t.chown, slotGroup)
	// Sticky (review of #284): no box unlinks or renames another's entries.
	w("%s 3770 \"$SLOT_DIR\"\n", t.chmod)
	// The line's directory and the files every box rewrites are root's.
	// Every name in the slot directory is a box user's to plant first, as a
	// link, a file or a directory, at any time (reviews of #284 and #290).
	// So root never follows, chmods, chowns or moves onto such a name. What
	// stands there is moved into a quarantine directory only root can
	// reach, beside the slot directory, under a name that cannot be
	// planted; what root makes there it makes as a temporary entry of its
	// own (mktemp, which a sticky directory keeps a box from removing or
	// renaming), gives owner and mode, and renames over the name without
	// following a link there; and what then stands under the name is
	// checked, or the script stops. The line is made afresh on every
	// install: its reservations are swept once.
	noFollow := "-fh"
	if p.goos == "linux" {
		noFollow = "-fT"
	}
	w("ASIDE=\"$(%s \"$SLOT_DIR\")/.kiln-aside\"\n", t.dirname)
	w("[ ! -L \"$ASIDE\" ] || die \"$ASIDE is a symlink\"\n")
	w("%s -p -m 700 \"$ASIDE\"\n", t.mkdir)
	// One there already is used only as root's own, 0700, never a link:
	// what root sets aside goes nowhere a box reaches (#290 re-review).
	w("if [ -L \"$ASIDE\" ] || [ ! -d \"$ASIDE\" ] || [ \"$(%s \"$ASIDE\")\" != 0 ]; then die \"$ASIDE is not root's own directory\"; fi\n", t.statOwner)
	w("amode=$(%s \"$ASIDE\")\n", t.statMode)
	w("[ \"$amode\" = 700 ] || [ \"$amode\" = 0700 ] || die \"$ASIDE is mode $amode, not 0700: only root may reach what is set aside\"\n")
	w("QUARANTINE=$(%s -d \"$ASIDE/XXXXXX\")\n", t.mktemp)
	w("qtmp=$(%s -d \"$SLOT_DIR/.kiln-root.XXXXXX\")\n", t.mktemp)
	w("%s -h root:%s \"$qtmp\"\n", t.chown, slotGroup)
	w("%s 3770 \"$qtmp\"\n", t.chmod)
	w("if [ -e \"$SLOT_DIR/queue\" ] || [ -L \"$SLOT_DIR/queue\" ]; then %s %s \"$SLOT_DIR/queue\" \"$QUARANTINE/queue\"; fi\n", t.mv, noFollow)
	w("%s %s \"$qtmp\" \"$SLOT_DIR/queue\"\n", t.mv, noFollow)
	w("if [ -L \"$SLOT_DIR/queue\" ] || [ ! -d \"$SLOT_DIR/queue\" ] || [ \"$(%s \"$SLOT_DIR/queue\")\" != 0 ]; then die \"$SLOT_DIR/queue is not root's directory: a box raced this script; run it again\"; fi\n", t.statOwner)
	p.queueFileSteps(w, t)
}

// userLockSteps makes the shared user's run lock (ADR 0017 amendment 1): a
// file of root's the box user can open to lock but neither delete nor
// replace, so the runs of the group take turns whatever one of them does.
func (p *boxUserPlan) userLockSteps(w func(string, ...any), t tools) {
	w("# 2d. The user's run lock (ADR 0017 amendment 1): a file of root's, mode 0644, in a\n")
	w("#     directory of root's, mode 0755. The box user opens it read-only to lock it; it\n")
	w("#     can neither delete nor replace it, so the boxes of the user take turns.\n")
	w("USER_LOCK=%s\n", sq(lock.SharedUserLockPathFor(p.goos, p.opts.User)))
	w("USER_LOCK_DIR=$(%s \"$USER_LOCK\")\n", t.dirname)
	w("d=$(%s \"$USER_LOCK_DIR\")\n", t.dirname)
	w("while :; do\n")
	w("  [ ! -L \"$d\" ] || die \"$d, above the user's run lock, is a symlink\"\n")
	w("  if [ -d \"$d\" ]; then\n")
	w("    [ \"$(%s \"$d\")\" = 0 ] || die \"$d, above the user's run lock, is not owned by root\"\n", t.statOwner)
	w("    if [ -n \"$(%s \"$d\" -maxdepth 0 -perm %s)\" ]; then die \"$d, above the user's run lock, is writable by others\"; fi\n", t.find, t.permAny)
	w("  fi\n")
	w("  [ \"$d\" = / ] && break\n")
	w("  d=$(%s \"$d\")\n", t.dirname)
	w("done\n")
	w("[ ! -L \"$USER_LOCK_DIR\" ] || die \"$USER_LOCK_DIR is a symlink\"\n")
	w("%s -p -m 755 \"$USER_LOCK_DIR\"\n", t.mkdir)
	w("%s 0:0 \"$USER_LOCK_DIR\"\n", t.chown)
	w("%s 755 \"$USER_LOCK_DIR\"\n", t.chmod)
	w("[ ! -L \"$USER_LOCK\" ] || die \"$USER_LOCK is a symlink\"\n")
	w("[ -e \"$USER_LOCK\" ] || : > \"$USER_LOCK\"\n")
	w("[ -f \"$USER_LOCK\" ] || die \"$USER_LOCK is not a plain file\"\n")
	w("%s 0:0 \"$USER_LOCK\"\n", t.chown)
	w("%s 644 \"$USER_LOCK\"\n", t.chmod)
	w("\n")
}

// queueFileSteps makes .seq, .turn and the salt (#288) afresh on every
// install: under a name only root holds, then renamed over the name without
// following a link there (mv -h on macOS, -T on Linux). Nothing that stands
// under the name is ever chmodded, chowned or written in place: a box user
// can make any name in the directory first, a hard link to a file of
// root's included (review of #290). A directory planted under the name is
// renamed aside first, so the file never lands inside it. What stands under
// the name after is checked: root's regular file, or the script stops. The
// salt, which keys the line's place names, is new each install: places from
// before it are swept as anyone's stale ones.
func (p *boxUserPlan) queueFileSteps(w func(string, ...any), t tools) {
	noFollow := "-fh"
	if p.goos == "linux" {
		noFollow = "-fT"
	}
	w("for e in \"$SLOT_DIR/queue/.seq:660\" \"$SLOT_DIR/queue/.turn:660\" \"$SLOT_DIR/.salt:640\"; do\n")
	w("  p=${e%%:*}\n")
	w("  mode=${e##*:}\n")
	w("  if [ -e \"$p\" ] || [ -L \"$p\" ]; then %s %s \"$p\" \"$QUARANTINE/${p##*/}\"; fi\n", t.mv, noFollow)
	w("  tmp=$(%s \"$(%s \"$p\")/.kiln-root.XXXXXX\")\n", t.mktemp, t.dirname)
	w("  if [ \"$mode\" = 640 ]; then /bin/dd if=/dev/urandom bs=32 count=1 2>/dev/null > \"$tmp\"; fi\n")
	w("  %s -h root:%s \"$tmp\"\n", t.chown, slotGroup)
	w("  %s \"$mode\" \"$tmp\"\n", t.chmod)
	w("  %s %s \"$tmp\" \"$p\"\n", t.mv, noFollow)
	w("  if [ -L \"$p\" ] || [ ! -f \"$p\" ] || [ \"$(%s \"$p\")\" != 0 ]; then die \"$p is not root's regular file: a box raced this script; run it again\"; fi\n", t.statOwner)
	w("done\n")
	w("if [ -n \"$(%s -A \"$QUARANTINE\")\" ]; then echo \"kiln: what stood in the slot directory is in $QUARANTINE, only root's: look, then remove it\" >&2; fi\n\n", t.ls)
}

func (p *boxUserPlan) closeHomeSteps(w func(string, ...any), t tools) {
	w("# 3. Close your home to every other user, after checking it is the home of your\n")
	w("#    account and owned by it. Its exact mode is recorded first and put back on\n")
	w("#    any failure; an ACL on it is left as it is.\n")
	w("[ ! -L \"$OPERATOR_HOME\" ] || die \"$OPERATOR_HOME is a symlink\"\n")
	if p.goos == "linux" {
		w("ohome=$(/usr/bin/getent passwd \"$OPERATOR\" | /usr/bin/cut -d: -f6)\n")
	} else {
		w("ohome=$(/usr/bin/dscl . -read \"/Users/$OPERATOR\" NFSHomeDirectory | /usr/bin/sed -n 's/^NFSHomeDirectory: //p')\n")
	}
	w("[ \"$ohome\" = \"$OPERATOR_HOME\" ] || die \"$OPERATOR_HOME is not the home of $OPERATOR ($ohome)\"\n")
	w("[ \"$(%s -u \"$OPERATOR\")\" = \"$OPERATOR_UID\" ] || die \"$OPERATOR is not uid $OPERATOR_UID\"\n", t.id)
	w("[ \"$(%s \"$OPERATOR_HOME\")\" = \"$OPERATOR_UID\" ] || die \"$OPERATOR_HOME is not owned by uid $OPERATOR_UID\"\n", t.statOwner)
	w("RHOME=$(cd -P -- \"$OPERATOR_HOME\" && pwd -P)\n")
	w("HOME_MODE=$(%s \"$OPERATOR_HOME\")\n", t.statMode)
	w("echo \"kiln migrate: $OPERATOR_HOME was mode $HOME_MODE (to put it back: sudo %s $HOME_MODE $OPERATOR_HOME)\"\n", t.chmod)
	w("HOME_CLOSED=1\n")
	w("%s 700 \"$OPERATOR_HOME\"\n\n", t.chmod)
}

// boundarySteps checks, as the box user, that nothing of the operator's is
// reachable, before anything of the box moves.
func (p *boxUserPlan) boundarySteps(w func(string, ...any), t tools) {
	w("# 4. The boundary, checked as the box user before anything of the box moves.\n")
	w("reachable=0\n")
	w("for p in %s; do\n", strings.Join(credentialDirs, " "))
	w("  if as_box %s -e \"$OPERATOR_HOME/$p\"; then echo \"kiln migrate: $BOX_USER can reach $OPERATOR_HOME/$p\" >&2; reachable=1; fi\n", t.test)
	w("done\n")
	w("if as_box %s \"$OPERATOR_HOME\" >/dev/null 2>&1; then echo \"kiln migrate: $BOX_USER can list $OPERATOR_HOME\" >&2; reachable=1; fi\n", t.ls)
	w("[ \"$reachable\" = 0 ] || die \"$BOX_USER can reach your home; fix the permissions above and run this again\"\n\n")
}

func (p *boxUserPlan) credentialSteps(w func(string, ...any), t tools) {
	w("# 5. Credential files the box refers to from your home: read as you, never through\n")
	w("#    a symlink, never from a credential directory or a copy of ~/.kube/config, and\n")
	w("#    written by the box user into its own directory.\n")
	w("copy_credential() {\n")
	w("  if as_operator %s -L \"$1\"; then die \"$1 is a symlink: point the box at the file itself\"; fi\n", t.test)
	w("  as_operator %s -f \"$1\" || die \"$1 is not a regular file\"\n", t.test)
	w("  dir=$(as_operator %s -c 'cd -P -- \"$(%s -- \"$1\")\" && pwd -P' sh \"$1\") || die \"cannot resolve the directory of $1\"\n", t.sh, t.dirname)
	w("  for c in %s; do\n", strings.Join(credentialDirs, " "))
	w("    real=$(as_operator %s -c 'cd -P -- \"$1\" 2>/dev/null && pwd -P' sh \"$OPERATOR_HOME/$c\") || real=\"$RHOME/$c\"\n", t.sh)
	w("    for cdir in \"$RHOME/$c\" \"$real\"; do\n")
	w("      if [ \"$dir\" = \"$cdir\" ] || [ \"${dir#\"$cdir/\"}\" != \"$dir\" ]; then die \"$1 is in $OPERATOR_HOME/$c: the box user never gets your credentials\"; fi\n")
	w("    done\n")
	w("  done\n")
	w("  if as_operator /usr/bin/cmp -s -- \"$1\" \"$OPERATOR_HOME/.kube/config\"; then die \"$1 is a copy of $OPERATOR_HOME/.kube/config\"; fi\n")
	w("  as_operator %s -- \"$1\" > \"$KILN_TMP/cred\"\n", t.cat)
	w("  as_box %s -c 'umask 077; %s > \"$1.new\" && %s -f \"$1.new\" \"$1\"' sh \"$2\" < \"$KILN_TMP/cred\"\n", t.sh, t.cat, t.mv)
	w("  %s -f \"$KILN_TMP/cred\"\n", t.rm)
	w("}\n")
	if len(p.installs) == 0 {
		w("# (none)\n")
	}
	for _, in := range p.installs {
		w("copy_credential %s %s\n", sq(in[0]), sq(in[1]))
	}
	w("\n")
}

func (p *boxUserPlan) checkoutSteps(w func(string, ...any), t tools) {
	w("# 6. The checkout: read as you, written as the box user into a staging directory\n")
	w("#    that is moved into place last. Your clone stays where it is.\n")
	w("if [ -e \"$DEST\" ] || [ -L \"$DEST\" ]; then\n")
	w("  [ \"$(as_box %s \"$DEST/.kiln/migrated-from\")\" = \"$SRC\" ] || die \"$DEST exists but is not a complete copy of $SRC (.kiln/migrated-from): move it aside and run this again\"\n", t.cat)
	w("  echo \"kiln migrate: $DEST is already copied; keeping it\"\n")
	w("else\n")
	w("  if as_box %s -e \"$DEST.partial\"; then die \"$DEST.partial is left from an earlier run: move it aside and run this again\"; fi\n", t.test)
	w("  as_box %s -m 750 \"$DEST.partial\"\n", t.mkdir)
	w("  as_operator %s -C \"$SRC\" -cf - . > \"$KILN_TMP/checkout.tar\"\n", t.tar)
	w("  as_box %s -C \"$DEST.partial\" -xf - < \"$KILN_TMP/checkout.tar\"\n", t.tar)
	w("  %s -f \"$KILN_TMP/checkout.tar\"\n", t.rm)
	w("  as_box %s -R u-s,g-s,o-rwx \"$DEST.partial\"\n", t.chmod)
	w("  if [ -n \"$(as_box %s \"$DEST.partial\" -perm -4000 -o -perm -2000)\" ]; then die \"setuid or setgid files remain in the copy\"; fi\n", t.find)
	w("  if [ -n \"$(as_box %s \"$DEST.partial/.kiln\" -type l 2>/dev/null)\" ]; then die \"a symlink under $SRC/.kiln: remove it and run this again\"; fi\n", t.find)
	w("  as_box %s -C \"$DEST.partial\" worktree prune\n", t.git)
	for _, u := range p.remoteURLs {
		w("  as_box %s -C \"$DEST.partial\" remote set-url %s %s\n", t.git, sq(u[0]), sq(u[1]))
	}
	for _, u := range p.pushURLs {
		w("  as_box %s -C \"$DEST.partial\" remote set-url --push %s %s\n", t.git, sq(u[0]), sq(u[1]))
	}
	w("  as_box %s -p \"$DEST.partial/.kiln\"\n", t.mkdir)
	w("  as_box %s -c 'printf \"%%s\\n\" \"$1\" > \"$2\"' sh \"$SRC\" \"$DEST.partial/.kiln/migrated-from\"\n", t.sh)
	w("  as_box %s \"$DEST.partial\" \"$DEST\"\n", t.mv)
	w("fi\n\n")
}

// wardenName is the warden the box is configured with: KILN_WARDEN from
// its unit, or warden on its PATH.
func (p *boxUserPlan) wardenName() string {
	if v := p.daemon.env["KILN_WARDEN"]; v != "" {
		return v
	}
	return "warden"
}

// wardenKeySteps reads the box user's own warden key, for the unit to pin
// it (ADR 0017), on a box whose unit already trusted keys. Warden makes the
// key on first use, in the box user's home, mode 0600.
//
// The script resolves the box's warden (KILN_WARDEN, or warden) once, as
// the box user on the box's PATH. The box user reads that file once into a
// directory in the script's own temp directory, which the box user can read
// and not write, and which is opened to it for this step only; root hashes
// that copy and the box user runs it: `warden key show`, in the
// box's checkout (warden needs a repository), with only HOME and the box's
// PATH. So the file hashed is the file run; that the original could have
// been replaced before shows as its checksum, which the script prints with
// its path and the fingerprint before the cutover. Warden's exit status is
// checked before anything it said is read, and only the fingerprint line
// counts, in exactly the forms doctor accepts: 16 lowercase hex digits, or
// an SSH key's SHA256: and 43 base64 characters where the checkout's gate
// signs with one. The private key is never read,
// and nothing else warden prints reaches the unit.
func (p *boxUserPlan) wardenKeySteps(w func(string, ...any), t tools) {
	w("# 6b. The box user's own warden key: warden makes it on first use, in the box\n")
	w("#     user's home. Only its fingerprint is read, and pinned in the unit\n")
	w("#     (KILN_TRUSTED_KEYS), ahead of the keys the installed box trusts.\n")
	w("BOX_WARDEN=%s\n", sq(p.wardenName()))
	w("WARDEN=$(cd \"$DEST\" && as_box /usr/bin/env -i HOME=\"$BOX_HOME\" PATH=\"$BOX_PATH\" /bin/sh -c 'command -v -- \"$1\"' sh \"$BOX_WARDEN\") || WARDEN=''\n")
	w("[ -n \"$WARDEN\" ] && [ \"${WARDEN#/}\" != \"$WARDEN\" ] || die \"$BOX_USER finds no $BOX_WARDEN on the box's PATH, $BOX_PATH\"\n")
	w("as_box %s -f \"$WARDEN\" || die \"$WARDEN is not a file\"\n", t.test)
	// kiln's temp directory holds nothing else by now (the staged
	// credentials and the checkout's archive are gone); it is opened to the
	// box user for the copy only, and closed again once warden has run.
	w("%s 711 \"$KILN_TMP\"\n", t.chmod)
	w("%s -m 755 \"$KILN_TMP/warden.d\"\n", t.mkdir)
	w("as_box %s \"$WARDEN\" > \"$KILN_TMP/warden.d/warden\" || die \"$BOX_USER cannot read $WARDEN\"\n", t.cat)
	w("%s 555 \"$KILN_TMP/warden.d/warden\"\n", t.chmod)
	w("WARDEN_SHA256=$(%s \"$KILN_TMP/warden.d/warden\" | %s 's/ .*//') || WARDEN_SHA256=''\n", t.sha256, t.sed)
	w("[ \"${#WARDEN_SHA256}\" = 64 ] || die \"cannot take the SHA-256 of the copy of $WARDEN\"\n")
	w("KEY_SHOW=$(cd \"$DEST\" && as_box /usr/bin/env -i HOME=\"$BOX_HOME\" PATH=\"$BOX_PATH\" \"$KILN_TMP/warden.d/warden\" key show 2>/dev/null) || die \"$WARDEN key show failed as $BOX_USER, in $DEST\"\n")
	w("%s 700 \"$KILN_TMP\"\n", t.chmod)
	// warden's own fingerprint, or an SSH key's where the checkout's gate
	// signs with one: exactly the forms doctor accepts.
	w("BOX_KEY=$(printf '%%s\\n' \"$KEY_SHOW\" | %s -n 's|^fingerprint: \\([0-9a-f]\\{16\\}\\)$|\\1|p; s|^fingerprint: \\(SHA256:[A-Za-z0-9+/]\\{43\\}\\)$|\\1|p')\n", t.sed)
	w("if ! { [ \"${#BOX_KEY}\" = 16 ] || [ \"${#BOX_KEY}\" = 50 ]; } || ! printf '%%s\\n' \"$BOX_KEY\" | %s -qxE '[0-9a-f]{16}|SHA256:[A-Za-z0-9+/]{43}'; then\n", t.grep)
	w("  die \"$WARDEN gave $BOX_USER no single signing key fingerprint (warden key show, in $DEST)\"\n")
	w("fi\n")
	w("pin_box_key() {\n")
	// Counted per occurrence, not per line: the plist holds its whole
	// environment on one line.
	w("  [ \"$(%s -o %s \"$1\" | %s -c .)\" = 1 ] || die \"the unit does not hold the key's mark once\"\n",
		t.grep, sq(boxWardenKeyMark), t.grep)
	// '|' is in neither form: an SSH fingerprint holds '/' and '+'.
	w("  %s \"s|%s|$BOX_KEY|\" \"$1\" > \"$1.keyed\"\n", t.sed, boxWardenKeyMark)
	w("  %s -f \"$1.keyed\" \"$1\"\n", t.mv)
	w("}\n")
	w("echo \"kiln migrate: pinning $BOX_USER's own warden key $BOX_KEY, as named by $WARDEN (SHA-256 $WARDEN_SHA256): check that this is the warden you installed\"\n\n")
}

func (p *boxUserPlan) unitSteps(w func(string, ...any), t tools) {
	w("# 7. The new unit, written now and started only after the preflight below.\n")
	w("[ ! -L \"$DAEMON_ASIDE\" ] || die \"$DAEMON_ASIDE is a symlink\"\n")
	w("%s -p -m 755 \"$DAEMON_ASIDE\"\n", t.mkdir)
	w("[ ! -L \"$DAEMON_UNIT\" ] || die \"$DAEMON_UNIT is a symlink\"\n")
	w("[ ! -e \"$DAEMON_UNIT\" ] || die \"$DAEMON_UNIT exists: this box looks migrated already (kiln box list)\"\n")
	w("%s > \"$KILN_TMP/unit\" <<'KILN_UNIT'\n%sKILN_UNIT\n", t.cat, p.unit())
	if p.pinsWardenKey {
		w("pin_box_key \"$KILN_TMP/unit\"\n")
	}
	if p.goos == "linux" {
		w("[ ! -L \"$DAEMON_TIMER\" ] || die \"$DAEMON_TIMER is a symlink\"\n")
		w("[ ! -e \"$DAEMON_TIMER\" ] || die \"$DAEMON_TIMER exists: this box looks migrated already (kiln box list)\"\n")
		w("%s > \"$KILN_TMP/timer\" <<'KILN_UNIT'\n%sKILN_UNIT\n", t.cat, p.daemon.timer())
		w("INSTALLED=1\n")
		w("%s -m 644 -o root -g root \"$KILN_TMP/unit\" \"$DAEMON_UNIT\"\n", t.install)
		w("%s -m 644 -o root -g root \"$KILN_TMP/timer\" \"$DAEMON_TIMER\"\n", t.install)
		w("/bin/systemctl daemon-reload\n\n")
		return
	}
	w("/usr/bin/plutil -lint \"$KILN_TMP/unit\" >/dev/null || die \"the generated unit is not a valid plist\"\n")
	w("INSTALLED=1\n")
	w("%s -m 644 -o root -g wheel \"$KILN_TMP/unit\" \"$DAEMON_UNIT\"\n\n", t.install)
}

func (p *boxUserPlan) preflightSteps(w func(string, ...any), t tools) {
	w("# 8. Preflight: the box must be able to work as the box user before it stops\n")
	w("#    running as you. A refusal here puts everything back.\n")
	w("[ -n \"$APP_ID\" ] || die \"the box's unit has no KILN_GITHUB_APP_ID: a daemon cannot read your kiln login token; set up the GitHub App (kiln app create), reinstall the box, and run this again\"\n")
	w("as_box %s -r \"$APP_KEY\" || die \"$BOX_USER cannot read the GitHub App key $APP_KEY\"\n", t.test)
	w("as_box %s -x \"$EXE\" || die \"$BOX_USER cannot run $EXE\"\n", t.test)
	switch {
	case p.opts.WithoutDocker:
		w("warn \"migrating without a Docker engine for $BOX_USER (--without-docker): image builds and service containers will fail\"\n")
	case p.dockerSocket() == "":
		w("warn \"DOCKER_HOST is not a unix socket, so this script cannot check that $BOX_USER reaches it\"\n")
	case p.opts.DockerHost != "" && p.opts.DockerHost != containerguard.DefaultHost:
		// The box user's own engine cannot be up before the box user
		// exists, which is this script: once there, it must be the box
		// user's to write.
		w("if as_box %s -e \"$DOCKER_SOCKET\"; then\n", t.test)
		w("  as_box %s -w \"$DOCKER_SOCKET\" || die \"$BOX_USER cannot write the Docker socket $DOCKER_SOCKET, so it cannot use the engine\"\n", t.test)
		w("  as_box %s -S \"$DOCKER_SOCKET\" || die \"$DOCKER_SOCKET is not a socket\"\n", t.test)
		w("else\n")
		w("  warn \"no engine answers at $DOCKER_SOCKET yet: start one as $BOX_USER (colima or Lima, as that user); until it answers, the box's trusted runs wait\"\n")
		w("fi\n")
	default:
		w("as_box %s -w \"$DOCKER_SOCKET\" || die \"$BOX_USER cannot write the Docker socket $DOCKER_SOCKET, so it cannot use the engine\"\n", t.test)
		w("as_box %s -S \"$DOCKER_SOCKET\" || die \"$BOX_USER reaches no Docker engine at $DOCKER_SOCKET: start one as $BOX_USER (colima, Lima), set DOCKER_HOST in the box's unit and reinstall it, or run kiln box install --user again with --without-docker for a box that needs none\"\n", t.test)
	}
	if p.goos == "linux" {
		w("others=$(as_operator %s \"$OPERATOR_HOME/.config/systemd/user\" 2>/dev/null | %s -c '^de[.]klarlabs[.]kiln[.].*[.]timer$' || true)\n", t.ls, t.grep)
	} else {
		w("others=$(as_operator %s \"$OPERATOR_HOME/Library/LaunchAgents\" 2>/dev/null | %s -c '^de[.]klarlabs[.]kiln[.].*[.]plist$' || true)\n", t.ls, t.grep)
	}
	w("if [ \"${others:-0}\" -gt 1 ]; then warn \"other boxes still run as $OPERATOR and take their build slots from their own cache, not $SLOT_DIR: migrate them too (kiln box install --user auto), or until then reinstall each with KILN_SLOT_DIR=$SLOT_DIR exported, after logging in again so $OPERATOR is in the %s group\"; fi\n", slotGroup)
	var dirs []string
	for d := range strings.SplitSeq(p.path, string(os.PathListSeparator)) {
		if d != "" && !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	if d := filepath.Dir(p.daemon.exe); !slices.Contains(dirs, d) {
		dirs = append(dirs, d)
	}
	quoted := make([]string, len(dirs))
	for i, d := range dirs {
		quoted[i] = sq(d)
	}
	w("for d in %s; do\n", strings.Join(quoted, " "))
	w("  if as_operator %s -w \"$d\"; then warn \"$OPERATOR can write $d, which $BOX_USER runs tools from: while any box still runs as $OPERATOR, a fork there can replace them\"; fi\n", t.test)
	w("done\n\n")
}

func (p *boxUserPlan) cutOverSteps(w func(string, ...any)) {
	w("# 9. Cut over: wait for a tick in flight to finish, stop the box running as you,\n")
	w("#    and start it as the box user. Any failure here puts the old unit back.\n")
	w("as_operator /bin/mkdir -p -m 700 \"$AGENT_ASIDE\"\n")
	w("[ ! -e \"$MIGRATED\" ] && [ ! -L \"$MIGRATED\" ] || die \"$MIGRATED exists\"\n")
	if p.goos == "linux" {
		w("STOPPED=1\n")
		w("/bin/systemctl --machine=\"$OPERATOR@\" --user stop \"$LABEL.timer\" 2>/dev/null || true\n")
		w("# No new tick can start now; wait for one in flight by taking its repository\n")
		w("# lock (.kiln/lock, the flock every tick takes) as you.\n")
		w("as_operator /usr/bin/flock -w 1800 \"$SRC/.kiln/lock\" /bin/true ||\n")
		w("  die \"$LABEL did not finish its tick within 30 minutes; run this again when it is idle\"\n")
		w("/bin/systemctl --machine=\"$OPERATOR@\" --user disable --now \"$LABEL.timer\" 2>/dev/null || true\n")
		w("if [ -e \"$AGENT_UNIT\" ] || [ -L \"$AGENT_UNIT\" ]; then\n")
		w("  as_operator /bin/mv \"$AGENT_UNIT\" \"$MIGRATED\"\n")
		w("  MOVED=1\n")
		w("  as_operator /bin/mv \"$AGENT_SERVICE\" \"$MIGRATED_SERVICE\"\n")
		w("fi\n")
		w("/bin/systemctl enable --now \"$LABEL.timer\"\n")
		w("STARTED=1\n")
		w("echo \"kiln migrate: $LABEL now runs as $BOX_USER in $DEST\"\n")
		w("echo \"To roll back by hand:\"\n")
		w("echo \"  sudo /bin/systemctl disable --now $LABEL.timer\"\n")
		w("echo \"  sudo /bin/mv $DAEMON_UNIT $DAEMON_ASIDE/; sudo /bin/mv $DAEMON_TIMER $DAEMON_ASIDE/; sudo /bin/systemctl daemon-reload\"\n")
		w("echo \"  sudo -u $OPERATOR /bin/mv $MIGRATED $AGENT_UNIT; sudo -u $OPERATOR /bin/mv $MIGRATED_SERVICE $AGENT_SERVICE\"\n")
		w("echo \"  systemctl --user daemon-reload; systemctl --user enable --now $LABEL.timer   (as $OPERATOR)\"\n")
		w("echo \"  sudo /bin/chmod $HOME_MODE $OPERATOR_HOME\"\n")
		return
	}
	w("if [ -e \"$AGENT_UNIT\" ] || [ -L \"$AGENT_UNIT\" ]; then\n")
	w("  as_operator /bin/mv \"$AGENT_UNIT\" \"$MIGRATED\"\n")
	w("  MOVED=1\n")
	w("fi\n")
	w("# The old box is booted out while you hold its repository lock (.kiln/lock, the\n")
	w("# flock every tick takes): a tick in flight finishes first, and one that starts\n")
	w("# meanwhile finds the lock held and exits without doing anything.\n")
	w("STOPPED=1\n")
	w("as_operator /usr/bin/lockf -k -t 1800 \"$SRC/.kiln/lock\" /bin/sh -c '/bin/launchctl bootout \"gui/$1/$2\" 2>/dev/null; exit 0' sh \"$OPERATOR_UID\" \"$LABEL\" ||\n")
	w("  die \"$LABEL did not finish its tick within 30 minutes; run this again when it is idle\"\n")
	w("/bin/launchctl bootout \"gui/$OPERATOR_UID/$LABEL\" 2>/dev/null || true\n")
	w("if /bin/launchctl print \"gui/$OPERATOR_UID/$LABEL\" >/dev/null 2>&1; then die \"$LABEL is still loaded for $OPERATOR\"; fi\n")
	w("/bin/launchctl bootstrap system \"$DAEMON_UNIT\"\n")
	w("STARTED=1\n")
	w("echo \"kiln migrate: $LABEL now runs as $BOX_USER in $DEST\"\n")
	w("echo \"To roll back by hand:\"\n")
	w("echo \"  sudo /bin/launchctl bootout system/$LABEL\"\n")
	w("echo \"  sudo /bin/mv $DAEMON_UNIT $DAEMON_ASIDE/\"\n")
	w("echo \"  sudo -u $OPERATOR /bin/mv $MIGRATED $AGENT_UNIT\"\n")
	w("echo \"  sudo /bin/launchctl bootstrap gui/$OPERATOR_UID $AGENT_UNIT\"\n")
	w("echo \"  sudo /bin/chmod $HOME_MODE $OPERATOR_HOME\"\n")
}

// installAsUser is `kiln box install --user`: the script, never the change.
func (a *agent) installAsUser(ctx context.Context, io IO, o boxUserOptions, scriptPath string) error {
	p, err := newBoxUserPlan(a, o)
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	if err := p.planRemote(ctx); err != nil {
		return wrapExit(ExitConfig, err)
	}
	// The box leaves the operator's engine: a container there that can
	// write its files must be gone before the script exists.
	if err := checkLeftEngine(ctx, p.leftEnv, p.daemon.env, p.src, p.opts.LeftEngineGone); err != nil {
		return wrapExit(ExitConfig, err)
	}
	script := p.script()
	if scriptPath == "" {
		io.print(script)
		io.print("\n# Save the script above where only root can write it (sudo /usr/bin/install -m 600 -o root ...),\n# review that copy, and run it with: sudo /bin/sh <that copy>\n")
		return nil
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		return wrapExit(ExitError, err)
	}
	if err := os.Chmod(scriptPath, 0o600); err != nil {
		return wrapExit(ExitError, err)
	}
	io.printf("box %s moves to its own user %s (ADR 0015)\n", p.daemon.label, o.User)
	io.printf("  from   %s (left in place)\n", p.src)
	io.printf("  to     %s\n", p.dest)
	io.printf("  unit   %s\n", p.unitPath())
	io.printf("  runs   %s every %s\n", p.daemon.command(), p.daemon.every)
	for _, n := range p.notes {
		io.printf("  note   %s\n", n)
	}
	// The file kiln wrote is yours, and anything running as you could change
	// it between review and run: review and run a copy only root can write.
	rootCopy, group := "/var/root/kiln-migrate-"+p.name+".sh", "wheel"
	if p.goos == "linux" {
		rootCopy, group = "/root/kiln-migrate-"+p.name+".sh", "root"
	}
	io.printf("\nkiln has changed nothing. Copy the script where only root can change it, then\n"+
		"review that copy and run it:\n"+
		"  sudo /usr/bin/install -m 600 -o root -g %s %s %s\n"+
		"  sudo /usr/bin/less %s\n"+
		"  sudo /bin/sh %s\n", group, sq(scriptPath), rootCopy, rootCopy, rootCopy)
	io.print("You can read the box's logs after you log in again (you are added to its group).\n")
	io.printf("Then, as the box user, check the boundary:\n  sudo -H -u %s %s doctor --dir %s\n", sq(o.User), sq(p.daemon.exe), sq(p.dest))
	return nil
}

// planRemote moves the copy's github.com SSH remote to HTTPS, as a plain
// install does in place: the box user pushes with kiln's token and has no
// SSH key. It reads the operator's clone and changes nothing in it.
func (p *boxUserPlan) planRemote(ctx context.Context) error {
	remote, err := watchedRemote(p.src)
	if err != nil {
		return err
	}
	run := execx.NewSystem()
	git := func(args ...string) string {
		res, err := run.Run(ctx, execx.Cmd{Name: "git", Args: append([]string{"-C", p.src}, args...)})
		if err != nil {
			return ""
		}
		return strings.TrimSpace(res.Stdout)
	}
	if https, ok := gitcred.GitHubHTTPS(git("remote", "get-url", remote)); ok {
		p.remoteURLs = append(p.remoteURLs, [2]string{remote, https})
	}
	if push := git("config", "--get", "remote."+remote+".pushurl"); push != "" {
		if https, ok := gitcred.GitHubHTTPS(push); ok {
			p.pushURLs = append(p.pushURLs, [2]string{remote, https})
		}
	}
	for _, u := range slices.Concat(p.remoteURLs, p.pushURLs) {
		if err := printable("remote", u[0]+u[1]); err != nil {
			return err
		}
	}
	return nil
}

// installedUnit is what an installed box's own unit says it runs.
type installedUnit struct {
	exe, command, workdir, path string
	// args are the program's arguments, the command first.
	args  []string
	every time.Duration
	env   map[string]string
}

var (
	plistArgs     = regexp.MustCompile(`(?s)<key>ProgramArguments</key>\s*<array>(.*?)</array>`)
	plistString   = regexp.MustCompile(`<string>([^<]*)</string>`)
	plistInterval = regexp.MustCompile(`<key>StartInterval</key>\s*<integer>(\d+)</integer>`)
	timerInterval = regexp.MustCompile(`(?m)^OnUnitActiveSec=(\d+)s$`)
)

// readInstalledUnit reads the settings of the box installed for a: its
// LaunchAgent (macOS) or systemd user unit (Linux). The migration moves that
// box as it is, not as the current shell would install it.
func readInstalledUnit(a *agent) (installedUnit, error) {
	in := installedUnit{env: map[string]string{}}
	if a.goos == "linux" {
		return readInstalledService(a, in)
	}
	raw, err := os.ReadFile(a.unit)
	if err != nil {
		return in, fmt.Errorf("no box is installed for %s (%v): --user moves an installed box; "+
			"run `kiln box install` first", a.repo, err)
	}
	if m := plistArgs.FindSubmatch(raw); m != nil {
		var args []string
		for _, s := range plistString.FindAllSubmatch(m[1], -1) {
			args = append(args, unescapeXML(string(s[1])))
		}
		if len(args) >= 2 {
			in.exe, in.command, in.args = args[0], args[1], args[1:]
		}
	}
	if m := plistInterval.FindSubmatch(raw); m != nil {
		n, _ := strconv.Atoi(string(m[1]))
		in.every = time.Duration(n) * time.Second
	}
	if m := plistEnvDict.FindSubmatch(raw); m != nil {
		for _, e := range plistEnvEntry.FindAllSubmatch(m[1], -1) {
			in.env[unescapeXML(string(e[1]))] = unescapeXML(string(e[2]))
		}
	}
	in.path = in.env["PATH"]
	in.workdir, _ = unitWorkdir(a.unit)
	return in, in.check(a)
}

func readInstalledService(a *agent, in installedUnit) (installedUnit, error) {
	raw, err := os.ReadFile(a.servicePath())
	if err != nil {
		return in, fmt.Errorf("no box is installed for %s (%v): --user moves an installed box; "+
			"run `kiln box install` first", a.repo, err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		// systemd allows blanks around '=': each line is read by its key.
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		line = key + "=" + value
		switch {
		case strings.HasPrefix(line, "ExecStart="):
			f := strings.Fields(strings.TrimPrefix(line, "ExecStart="))
			if len(f) >= 2 {
				in.exe, in.command, in.args = systemdUnescape(f[0]), f[1], f[1:]
			}
		case strings.HasPrefix(line, "EnvironmentFile="):
			// Its values would have to be copied into the unit to keep them,
			// and a file is where a secret goes: refused, named (#381).
			return in, fmt.Errorf("the unit %s reads %s: kiln box install does not copy an "+
				"EnvironmentFile's values into the unit it writes. Move what the box needs from it into "+
				"the installing shell, or keep this unit as it is", a.servicePath(), strings.TrimPrefix(line, "EnvironmentFile="))
		case strings.HasPrefix(line, "WorkingDirectory="):
			in.workdir = systemdUnescape(strings.TrimPrefix(line, "WorkingDirectory="))
		case strings.HasPrefix(line, "Environment="):
			// Every assignment on the line, or none: a line half understood
			// is never copied into the unit install writes (#381).
			words, err := systemdWordsChecked(value)
			if err != nil {
				return in, fmt.Errorf("the unit %s has an Environment= line kiln box install cannot read (%v): "+
					"keep this unit as it is, or write it again by hand", a.servicePath(), err)
			}
			for _, w := range words {
				k, val, ok := strings.Cut(w, "=")
				if !ok || k == "" {
					return in, fmt.Errorf("the unit %s has an Environment= line with a word that is not an "+
						"assignment: keep this unit as it is, or write it again by hand", a.servicePath())
				}
				in.env[k] = systemdUnescape(val)
			}
		}
	}
	if timer, err := os.ReadFile(a.unit); err == nil {
		if m := timerInterval.FindSubmatch(timer); m != nil {
			n, _ := strconv.Atoi(string(m[1]))
			in.every = time.Duration(n) * time.Second
		}
	}
	in.path = in.env["PATH"]
	return in, in.check(a)
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (in installedUnit) check(a *agent) error {
	for k := range in.env {
		if !envName.MatchString(k) {
			return fmt.Errorf("the unit %s sets %q, which is not a variable name: reinstall it with "+
				"`kiln box install`, then run this again", a.unit, k)
		}
	}
	if in.exe == "" || (in.command != "watch" && in.command != "poll") || in.every <= 0 || in.workdir == "" {
		return fmt.Errorf("cannot read the installed box's unit %s (program, command, interval and "+
			"directory): reinstall it with `kiln box install`, then run this again", a.unit)
	}
	if !sameDir(in.workdir, a.repo) {
		return fmt.Errorf("the unit %s runs in %s, not %s", a.unit, in.workdir, a.repo)
	}
	return nil
}

func unescapeXML(s string) string {
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&#34;", `"`,
		"&#xA;", "\n", "&#xD;", "\r", "&#x9;", "\t", "&amp;", "&").Replace(s)
}

// systemdEscape and systemdUnescape handle the one specifier character a
// plain value can hold: % (systemd expands %h, %u, … in unit values).
func systemdEscape(s string) string { return strings.ReplaceAll(s, "%", "%%") }

// systemdEnvironment is one Environment= line: quoted, with \, " and %
// escaped, so a value can neither end the assignment nor name a specifier.
func systemdEnvironment(k, v string) string {
	return fmt.Sprintf("Environment=\"%s=%s\"", k, strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(v))
}
func systemdUnescape(s string) string { return strings.ReplaceAll(s, "%%", "%") }

// currentOperator is the user running kiln, and their home.
func currentOperator() (boxUserOptions, error) {
	u, err := user.Current()
	if err != nil {
		return boxUserOptions{}, err
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return boxUserOptions{}, fmt.Errorf("uid %q: %w", u.Uid, err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return boxUserOptions{}, err
	}
	return boxUserOptions{Operator: u.Username, OperatorUID: uid, OperatorHome: home}, nil
}

// boxSystemUnitDirs are where a box that runs as its own user has its unit.
var boxSystemUnitDirs = func() []string {
	switch runtime.GOOS {
	case "darwin":
		return []string{"/Library/LaunchDaemons"}
	case "linux":
		return []string{"/etc/systemd/system"}
	}
	return nil
}()

// boxUsersDir holds the users' homes doctor probes as a box user.
var boxUsersDir = func() string {
	if runtime.GOOS == "darwin" {
		return "/Users"
	}
	return "/home"
}()

// daemonUnitFor is the system unit of the box labelled label, if any.
func daemonUnitFor(label string) string {
	for _, dir := range boxSystemUnitDirs {
		for _, ext := range []string{".plist", ".service"} {
			unit := filepath.Join(dir, label+ext)
			if _, err := os.Lstat(unit); err == nil {
				return unit
			}
		}
	}
	return ""
}

// uninstallDaemon prints what removing a box that runs as its own user
// takes: it is a system unit, and kiln never runs anything as root.
func (a *agent) uninstallDaemon(io IO, unit string) {
	io.printf("%s runs as its own user from the system unit %s.\n", a.label, unit)
	io.print("Removing it needs root, which kiln never uses. Run:\n")
	if strings.HasSuffix(unit, ".plist") {
		io.printf("  sudo /bin/launchctl bootout system/%s\n", a.label)
		io.print("  sudo /bin/mkdir -p -m 755 /Library/kiln-migrated\n")
		io.printf("  sudo /bin/mv %s /Library/kiln-migrated/%s.plist.removed\n", sq(unit), a.label)
	} else {
		io.printf("  sudo /bin/systemctl disable --now %s.timer\n", a.label)
		timer := strings.TrimSuffix(unit, ".service") + ".timer"
		io.print("  sudo /bin/mkdir -p -m 755 /etc/kiln-migrated\n")
		io.printf("  sudo /bin/mv %s /etc/kiln-migrated/%s.service.removed; sudo /bin/mv %s /etc/kiln-migrated/%s.timer.removed\n",
			sq(unit), a.label, sq(timer), a.label)
		io.print("  sudo /bin/systemctl daemon-reload\n")
	}
	io.print("The box user, its home and its checkout are left as they are.\n")
}

// boxUserUID is the user database: a name's uid. A test stands in its own.
var boxUserUID = func(name string) (int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(u.Uid)
}
