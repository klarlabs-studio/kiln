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

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
)

// A box that runs as the operator gives every run, a fork's included, the
// operator's uid and HOME: ~/.kube, ~/.aws, ~/.config/gcloud, ~/.azure,
// ~/.ssh and the login keychain (#227). ADR 0014 moves each box to a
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
	dest    string // the box user's copy
	daemon  *agent // the unit, rendered for the box user
	path    string // PATH without entries the box user cannot reach
	// installs are credential files copied into the box home: [from, to].
	installs [][2]string
	// remoteURLs move the copy's remote to HTTPS: [remote, url], and
	// [remote, push url] in pushURLs.
	remoteURLs, pushURLs [][2]string
	// notes are what the plan changed or dropped, for the operator to read.
	notes []string
}

var (
	boxUserName  = regexp.MustCompile(`^[_a-z][a-z0-9_-]{0,30}$`)
	operatorName = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]{0,63}$`)
)

// credentialFileVars are carried settings whose value is a file the box
// needs to read.
var credentialFileVars = map[string]bool{
	"KILN_GITHUB_APP_KEY_FILE":   true,
	"KILN_COSIGN_KEY":            true,
	"KILN_COSIGN_SIGNING_CONFIG": true,
	"KILN_COSIGN_TRUSTED_ROOT":   true,
	// The one kubeconfig a box opted into (#181), named twice in its unit.
	"KUBECONFIG":          true,
	execx.KubeconfigOptIn: true,
}

// printable refuses a value a script or a unit could be made to misread: a
// newline ends a heredoc or adds a systemd directive.
func printable(what, s string) error {
	for _, r := range s {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return fmt.Errorf("%s %q holds a control character; kiln will not write it into a unit or a script", what, s)
		}
	}
	return nil
}

func newBoxUserPlan(a *agent, o boxUserOptions) (*boxUserPlan, error) {
	if !boxUserName.MatchString(o.User) || o.User == "root" || o.User == o.Operator {
		return nil, fmt.Errorf("--user %q: name a new, dedicated user (lower case, digits, _ or -; "+
			"not root and not you), such as _kiln", o.User)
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
	daemon.env = p.boxEnv(in.env)
	daemon.env["KILN_BOX_LOG"] = boxLogPath(p.dest)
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
Environment="PATH=%s"
%sExecStart=%s %s --once
ProtectHome=yes
PrivateTmp=yes
NoNewPrivileges=yes
`, systemdEscape(d.repo), p.opts.User, p.opts.User, systemdEscape(d.repo), systemdEscape(p.path), d.serviceEnv(),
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
  <key>ProcessType</key><string>Background</string>
</dict>
</plist>
`, xmlText(d.label), u, u, xmlText(d.exe), d.command(), xmlText(d.repo), xmlText(p.path), d.plistEnv(),
		int(d.every.Seconds()))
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
	rm, rmdir, sh, grep, sed, dirname, statMode, statOwner, permAny, asUser string
}

var darwinTools = tools{
	test: "/bin/test", cat: "/bin/cat", mv: "/bin/mv", mkdir: "/bin/mkdir", chmod: "/bin/chmod",
	chown: "/usr/sbin/chown", tar: "/usr/bin/tar", find: "/usr/bin/find", git: "/usr/bin/git", ls: "/bin/ls",
	id: "/usr/bin/id", date: "/bin/date", mktemp: "/usr/bin/mktemp", install: "/usr/bin/install", rm: "/bin/rm",
	rmdir: "/bin/rmdir", sh: "/bin/sh", grep: "/usr/bin/grep", sed: "/usr/bin/sed", dirname: "/usr/bin/dirname",
	statMode: "/usr/bin/stat -f %Lp", statOwner: "/usr/bin/stat -f %u", permAny: "+0022",
	asUser: "/usr/bin/sudo -n -H -u",
}

var linuxTools = tools{
	test: "/usr/bin/test", cat: "/bin/cat", mv: "/bin/mv", mkdir: "/bin/mkdir", chmod: "/bin/chmod",
	chown: "/bin/chown", tar: "/bin/tar", find: "/usr/bin/find", git: "/usr/bin/git", ls: "/bin/ls",
	id: "/usr/bin/id", date: "/bin/date", mktemp: "/bin/mktemp", install: "/usr/bin/install", rm: "/bin/rm",
	rmdir: "/bin/rmdir", sh: "/bin/sh", grep: "/bin/grep", sed: "/bin/sed", dirname: "/usr/bin/dirname",
	statMode: "/usr/bin/stat -c %a", statOwner: "/usr/bin/stat -c %u", permAny: "/0022",
	asUser: "/sbin/runuser -u",
}

// script is the migration ADR 0014 describes, for the owner to review and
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
	w("# Nothing has been changed yet. Review every line, then run it as root:\n")
	w("#   sudo /bin/sh <this file>\n")
	w("# What and why: docs/adr/0014-boxes-run-as-their-own-user.md.\n")
	w("# Root changes only the box user's record, the box home directory itself, your\n")
	w("# home directory's mode and the new unit. Inside the box home everything is done\n")
	w("# as the box user, inside your home as you. Nothing of yours is deleted, and a\n")
	w("# failure before the box starts as the box user puts back what was changed.\n")
	w("set -eu\n")
	w("PATH=/usr/bin:/bin:/usr/sbin:/sbin\n")
	w("export PATH\n")
	w("umask 022\n\n")

	w("BOX_USER=%s\nBOX_HOME=%s\nOPERATOR=%s\nOPERATOR_UID=%s\nOPERATOR_HOME=%s\n",
		sq(p.opts.User), sq(p.boxHome), sq(p.opts.Operator), sq(strconv.Itoa(p.opts.OperatorUID)), sq(p.opts.OperatorHome))
	w("NAME=%s\nSRC=%s\nDEST=%s\nLABEL=%s\nEXE=%s\n", sq(p.name), sq(p.src), sq(p.dest), sq(p.daemon.label), sq(p.daemon.exe))
	w("AGENT_UNIT=%s\nDAEMON_UNIT=%s\n", sq(agentUnit), sq(p.unitPath()))
	if p.goos == "linux" {
		w("AGENT_SERVICE=%s\nDAEMON_TIMER=%s\n", sq(strings.TrimSuffix(agentUnit, ".timer")+".service"),
			sq(strings.TrimSuffix(p.unitPath(), ".service")+".timer"))
	}
	w("APP_ID=%s\nAPP_KEY=%s\nDOCKER_SOCKET=%s\nTRUSTED_KEYS=%s\nSLOT_DIR=%s\n\n",
		sq(p.daemon.env["KILN_GITHUB_APP_ID"]), sq(p.daemon.env["KILN_GITHUB_APP_KEY_FILE"]), sq(p.dockerSocket()),
		sq(p.daemon.env["KILN_TRUSTED_KEYS"]), sq(p.daemon.env["KILN_SLOT_DIR"]))

	w("die() { echo \"kiln migrate: $*\" >&2; exit 1; }\n")
	w("warn() { echo \"kiln migrate: WARNING: $*\" >&2; }\n")
	w("as_box() { %s \"$BOX_USER\" -- \"$@\"; }\n", t.asUser)
	w("as_operator() { %s \"$OPERATOR\" -- \"$@\"; }\n\n", t.asUser)
	w("STAMP=$(%s +%%Y%%m%%d%%H%%M%%S)\n", t.date)
	w("MIGRATED=\"$AGENT_UNIT.migrated-$STAMP\"\n")
	if p.goos == "linux" {
		w("MIGRATED_SERVICE=\"$AGENT_SERVICE.migrated-$STAMP\"\n")
	}
	w("HOME_MODE=''\nHOME_CLOSED=0\nINSTALLED=0\nMOVED=0\nSTOPPED=0\nKILN_TMP=''\n\n")
	p.rollback(w, t)
	w("trap rollback EXIT\n")
	w("trap 'exit 130' INT TERM HUP\n\n")

	w("[ \"$(%s -u)\" = 0 ] || die \"run this as root, after reviewing it: sudo /bin/sh <this file>\"\n", t.id)
	w("KILN_TMP=$(%s -d /tmp/kiln-migrate.XXXXXX)\n\n", t.mktemp)

	if p.goos == "linux" {
		p.linuxUser(w, t)
	} else {
		p.darwinUser(w, t)
	}
	p.boxHomeSteps(w, t)
	p.closeHomeSteps(w, t)
	p.boundarySteps(w, t)
	p.credentialSteps(w, t)
	p.checkoutSteps(w, t)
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
		w("      if [ -e \"$DAEMON_UNIT\" ]; then %s \"$DAEMON_UNIT\" \"$DAEMON_UNIT.failed-$STAMP\" || echo \"kiln migrate: move $DAEMON_UNIT aside by hand\" >&2; fi\n", t.mv)
		w("      if [ -e \"$DAEMON_TIMER\" ]; then %s \"$DAEMON_TIMER\" \"$DAEMON_TIMER.failed-$STAMP\" || echo \"kiln migrate: move $DAEMON_TIMER aside by hand\" >&2; fi\n", t.mv)
		w("      /bin/systemctl daemon-reload || true\n")
	} else {
		w("      /bin/launchctl bootout \"system/$LABEL\" 2>/dev/null || true\n")
		w("      if [ -e \"$DAEMON_UNIT\" ]; then %s \"$DAEMON_UNIT\" \"$DAEMON_UNIT.failed-$STAMP\" || echo \"kiln migrate: move $DAEMON_UNIT aside by hand\" >&2; fi\n", t.mv)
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
	w("  if [ -n \"$KILN_TMP\" ]; then %s -f \"$KILN_TMP\"/*; %s \"$KILN_TMP\" || true; fi\n", t.rm, t.rmdir)
	w("  exit \"$rc\"\n")
	w("}\n")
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
	w("  if /usr/sbin/dseditgroup -o checkmember -m \"$BOX_USER\" admin >/dev/null 2>&1; then die \"$BOX_USER is an administrator\"; fi\n")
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
	w("  [ \"$uid\" -lt 1000 ] 2>/dev/null || die \"$BOX_USER exists with uid $uid, not a system id (below 1000); this script does not change an existing user\"\n")
	w("  [ \"$shell\" = /usr/sbin/nologin ] || [ \"$shell\" = /sbin/nologin ] || [ \"$shell\" = /usr/bin/false ] || [ \"$shell\" = /bin/false ] || die \"$BOX_USER exists with shell $shell, not nologin; this script does not change an existing user\"\n")
	w("  [ \"$bhome\" = \"$BOX_HOME\" ] || die \"$BOX_USER exists with home $bhome, not $BOX_HOME; this script does not change an existing user\"\n")
	w("  if %s -nG \"$BOX_USER\" | %s -Eqw 'sudo|wheel|admin'; then die \"$BOX_USER is in an administrators' group\"; fi\n", t.id, t.grep)
	w("elif /usr/bin/getent group \"$BOX_USER\" >/dev/null; then\n")
	w("  die \"a group $BOX_USER exists without the user; this script never changes an existing group's id: resolve it by hand\"\n")
	w("else\n")
	w("  /usr/sbin/useradd --system --user-group --home-dir \"$BOX_HOME\" --no-create-home --shell /usr/sbin/nologin --comment \"Kiln box\" \"$BOX_USER\"\n")
	w("fi\n\n")
}

func (p *boxUserPlan) boxHomeSteps(w func(string, ...any), t tools) {
	w("# 2. The box home. Root makes the directory itself, in a parent only root can\n")
	w("#    write; everything inside it is made by the box user.\n")
	w("parent=$(%s \"$BOX_HOME\")\n", t.dirname)
	w("[ \"$(%s \"$parent\")\" = 0 ] || die \"$parent is not owned by root\"\n", t.statOwner)
	w("if [ -n \"$(%s \"$parent\" -maxdepth 0 -perm %s)\" ]; then die \"$parent is writable by others\"; fi\n", t.find, t.permAny)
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

func (p *boxUserPlan) closeHomeSteps(w func(string, ...any), t tools) {
	w("# 3. Close your home to every other user. Its mode is recorded first and put back\n")
	w("#    on any failure; an ACL on it is left as it is.\n")
	w("[ ! -L \"$OPERATOR_HOME\" ] || die \"$OPERATOR_HOME is a symlink\"\n")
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
	w("#    a symlink, and written by the box user into its own directory.\n")
	w("copy_credential() {\n")
	w("  if as_operator %s -L \"$1\"; then die \"$1 is a symlink: point the box at the file itself\"; fi\n", t.test)
	w("  as_operator %s -f \"$1\" || die \"$1 is not a regular file\"\n", t.test)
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
	w("  as_box %s -f \"$DEST/.kiln/migrated-from\" || die \"$DEST exists but is not a complete copy (no .kiln/migrated-from): move it aside and run this again\"\n", t.test)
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

func (p *boxUserPlan) unitSteps(w func(string, ...any), t tools) {
	w("# 7. The new unit, written now and started only after the preflight below.\n")
	w("[ ! -L \"$DAEMON_UNIT\" ] || die \"$DAEMON_UNIT is a symlink\"\n")
	w("[ ! -e \"$DAEMON_UNIT\" ] || die \"$DAEMON_UNIT exists: this box looks migrated already (kiln box list)\"\n")
	w("%s > \"$KILN_TMP/unit\" <<'KILN_UNIT'\n%sKILN_UNIT\n", t.cat, p.unit())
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
	default:
		w("as_box %s -S \"$DOCKER_SOCKET\" || die \"$BOX_USER reaches no Docker engine at $DOCKER_SOCKET: start one as $BOX_USER (colima, Lima), set DOCKER_HOST in the box's unit and reinstall it, or run kiln box install --user again with --without-docker for a box that needs none\"\n", t.test)
	}
	w("warn \"unless the warden key of $BOX_USER is in KILN_TRUSTED_KEYS, this box re-proves every commit instead of skipping: create it as $BOX_USER and add its public key (ADR 0014)\"\n")
	if p.goos == "linux" {
		w("others=$(as_operator %s \"$OPERATOR_HOME/.config/systemd/user\" 2>/dev/null | %s -c '^de[.]klarlabs[.]kiln[.].*[.]timer$' || true)\n", t.ls, t.grep)
	} else {
		w("others=$(as_operator %s \"$OPERATOR_HOME/Library/LaunchAgents\" 2>/dev/null | %s -c '^de[.]klarlabs[.]kiln[.].*[.]plist$' || true)\n", t.ls, t.grep)
	}
	w("if [ \"${others:-0}\" -gt 1 ] && [ -z \"$SLOT_DIR\" ]; then warn \"other boxes still run as $OPERATOR and take their build slots from another directory: migrate them too, or set a KILN_SLOT_DIR both users can write\"; fi\n")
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
	w("# 9. Cut over: stop the box running as you, and start it as the box user. Any\n")
	w("#    failure here puts the old unit back.\n")
	if p.goos == "linux" {
		w("STOPPED=1\n")
		w("/bin/systemctl --machine=\"$OPERATOR@\" --user disable --now \"$LABEL.timer\" 2>/dev/null || true\n")
		w("if [ -e \"$AGENT_UNIT\" ] || [ -L \"$AGENT_UNIT\" ]; then\n")
		w("  [ ! -e \"$MIGRATED\" ] && [ ! -L \"$MIGRATED\" ] || die \"$MIGRATED exists\"\n")
		w("  as_operator /bin/mv \"$AGENT_UNIT\" \"$MIGRATED\"\n")
		w("  MOVED=1\n")
		w("  as_operator /bin/mv \"$AGENT_SERVICE\" \"$MIGRATED_SERVICE\"\n")
		w("fi\n")
		w("/bin/systemctl enable --now \"$LABEL.timer\"\n")
		w("STARTED=1\n")
		w("echo \"kiln migrate: $LABEL now runs as $BOX_USER in $DEST\"\n")
		w("echo \"To roll back by hand:\"\n")
		w("echo \"  sudo /bin/systemctl disable --now $LABEL.timer\"\n")
		w("echo \"  sudo /bin/mv $DAEMON_UNIT $DAEMON_UNIT.off; sudo /bin/mv $DAEMON_TIMER $DAEMON_TIMER.off\"\n")
		w("echo \"  sudo -u $OPERATOR /bin/mv $MIGRATED $AGENT_UNIT; sudo -u $OPERATOR /bin/mv $MIGRATED_SERVICE $AGENT_SERVICE\"\n")
		w("echo \"  systemctl --user daemon-reload; systemctl --user enable --now $LABEL.timer   (as $OPERATOR)\"\n")
		w("echo \"  sudo /bin/chmod $HOME_MODE $OPERATOR_HOME\"\n")
		return
	}
	w("if [ -e \"$AGENT_UNIT\" ] || [ -L \"$AGENT_UNIT\" ]; then\n")
	w("  [ ! -e \"$MIGRATED\" ] && [ ! -L \"$MIGRATED\" ] || die \"$MIGRATED exists\"\n")
	w("  as_operator /bin/mv \"$AGENT_UNIT\" \"$MIGRATED\"\n")
	w("  MOVED=1\n")
	w("fi\n")
	w("STOPPED=1\n")
	w("/bin/launchctl bootout \"gui/$OPERATOR_UID/$LABEL\" 2>/dev/null || true\n")
	w("/bin/launchctl bootstrap system \"$DAEMON_UNIT\"\n")
	w("STARTED=1\n")
	w("echo \"kiln migrate: $LABEL now runs as $BOX_USER in $DEST\"\n")
	w("echo \"To roll back by hand:\"\n")
	w("echo \"  sudo /bin/launchctl bootout system/$LABEL\"\n")
	w("echo \"  sudo /bin/mv $DAEMON_UNIT $DAEMON_UNIT.off\"\n")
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
	script := p.script()
	if scriptPath == "" {
		io.print(script)
		io.print("\n# Review the script above, save it, and run it with: sudo /bin/sh <file>\n")
		return nil
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		return wrapExit(ExitError, err)
	}
	if err := os.Chmod(scriptPath, 0o600); err != nil {
		return wrapExit(ExitError, err)
	}
	io.printf("box %s moves to its own user %s (ADR 0014)\n", p.daemon.label, o.User)
	io.printf("  from   %s (left in place)\n", p.src)
	io.printf("  to     %s\n", p.dest)
	io.printf("  unit   %s\n", p.unitPath())
	io.printf("  runs   %s every %s\n", p.daemon.command(), p.daemon.every)
	for _, n := range p.notes {
		io.printf("  note   %s\n", n)
	}
	io.printf("\nkiln has changed nothing. Review the script, then run:\n  sudo /bin/sh %s\n", sq(scriptPath))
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
	every                       time.Duration
	env                         map[string]string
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
			in.exe, in.command = args[0], args[1]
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
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "ExecStart="):
			f := strings.Fields(strings.TrimPrefix(line, "ExecStart="))
			if len(f) >= 2 {
				in.exe, in.command = systemdUnescape(f[0]), f[1]
			}
		case strings.HasPrefix(line, "WorkingDirectory="):
			in.workdir = systemdUnescape(strings.TrimPrefix(line, "WorkingDirectory="))
		case strings.HasPrefix(line, "Environment="):
			v := strings.TrimPrefix(line, "Environment=")
			if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
				v = strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(v[1 : len(v)-1])
			}
			if k, val, ok := strings.Cut(v, "="); ok {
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
func systemdEscape(s string) string   { return strings.ReplaceAll(s, "%", "%%") }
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
		io.printf("  sudo /bin/mv %s %s.removed\n", sq(unit), sq(unit))
	} else {
		io.printf("  sudo /bin/systemctl disable --now %s.timer\n", a.label)
		timer := strings.TrimSuffix(unit, ".service") + ".timer"
		io.printf("  sudo /bin/mv %s %s.removed; sudo /bin/mv %s %s.removed\n", sq(unit), sq(unit), sq(timer), sq(timer))
	}
	io.print("The box user, its home and its checkout are left as they are.\n")
}
