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
)

// A box that runs as the operator gives every run, a fork's included, the
// operator's uid and HOME: ~/.kube, ~/.aws, ~/.config/gcloud, ~/.azure,
// ~/.ssh and the login keychain (#227). ADR 0014 moves each box to a
// dedicated system user whose home is its own and which cannot enter the
// operator's. Creating that user, closing the operator's home and starting a
// system daemon all need root, so `kiln box install --user` never does them:
// it writes them as a script for the owner to review and run with sudo.

// boxUserOptions are what `kiln box install --user` was told and found.
type boxUserOptions struct {
	User         string
	BoxHome      string // default: /Users/<user> (macOS), /var/lib/<user> (Linux)
	Operator     string
	OperatorUID  int
	OperatorHome string
}

// boxUserPlan is one box's move to its own user.
type boxUserPlan struct {
	opts    boxUserOptions
	goos    string
	boxHome string
	src     string // the operator's checkout, left in place
	dest    string // the box user's copy
	daemon  *agent // the unit, rendered for the box user
	path    string // PATH without entries the box user cannot reach
	// installs are credential files copied into the box home: [from, to].
	installs [][2]string
	// notes are what the plan changed or dropped, for the operator to read.
	notes []string
}

var boxUserName = regexp.MustCompile(`^[_a-z][a-z0-9_-]{0,30}$`)

// credentialFileVars are carried settings whose value is a file the box
// needs to read.
var credentialFileVars = map[string]bool{
	"KILN_GITHUB_APP_KEY_FILE":   true,
	"KILN_COSIGN_KEY":            true,
	"KILN_COSIGN_SIGNING_CONFIG": true,
	"KILN_COSIGN_TRUSTED_ROOT":   true,
}

func newBoxUserPlan(a *agent, o boxUserOptions) (*boxUserPlan, error) {
	if !boxUserName.MatchString(o.User) || o.User == "root" || o.User == o.Operator {
		return nil, fmt.Errorf("--user %q: name a new, dedicated user (lower case, digits, _ or -; "+
			"not root and not you), such as _kiln", o.User)
	}
	if o.OperatorHome == "" || !filepath.IsAbs(o.OperatorHome) {
		return nil, fmt.Errorf("cannot tell your home directory (%q)", o.OperatorHome)
	}
	if withinDir(a.exe, o.OperatorHome) {
		return nil, fmt.Errorf("the kiln binary %s is in your home, which the box user cannot enter once "+
			"it is closed: install kiln outside it (Homebrew, /usr/local/bin) and run this again", a.exe)
	}
	boxHome := o.BoxHome
	if boxHome == "" {
		boxHome = "/Users/" + o.User
		if a.goos == "linux" {
			boxHome = "/var/lib/" + o.User
		}
	}
	if !filepath.IsAbs(boxHome) || withinDir(boxHome, o.OperatorHome) {
		return nil, fmt.Errorf("--box-home %s must be an absolute path outside your home", boxHome)
	}

	p := &boxUserPlan{
		opts: o, goos: a.goos, boxHome: boxHome, src: a.repo,
		dest: filepath.Join(boxHome, "boxes", filepath.Base(a.repo)),
	}
	daemon := *a
	daemon.repo = p.dest
	daemon.env = p.boxEnv(a.env)
	p.daemon = &daemon
	p.path = p.boxPath(a.path())
	return p, nil
}

// boxEnv is the unit's environment for the box user: credential files under
// the operator's home are installed into the box home and referred to there,
// and anything else that points into the operator's home is dropped, since
// the box user cannot reach it.
func (p *boxUserPlan) boxEnv(carried map[string]string) map[string]string {
	env := map[string]string{"HOME": p.boxHome}
	for _, k := range slices.Sorted(maps.Keys(carried)) {
		v := carried[k]
		if !p.reachesOperatorHome(v) {
			env[k] = v
			continue
		}
		if credentialFileVars[k] && !strings.Contains(v, "://") {
			to := filepath.Join(p.boxHome, ".config", "kiln", filepath.Base(v))
			p.installs = append(p.installs, [2]string{v, to})
			env[k] = to
			p.notes = append(p.notes, fmt.Sprintf("%s: %s is installed for the box user as %s", k, v, to))
			continue
		}
		why := "the box user cannot reach it"
		if k == "DOCKER_HOST" {
			why = "the box user must not use your Docker engine, which can mount your home into a " +
				"container; give it its own (colima or Lima started as the box user) and set " +
				"DOCKER_HOST to that socket"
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

// unitPath is where the box user's unit is installed.
func (p *boxUserPlan) unitPath() string {
	if p.goos == "linux" {
		return "/etc/systemd/system/" + p.daemon.label + ".service"
	}
	return "/Library/LaunchDaemons/" + p.daemon.label + ".plist"
}

// unit is the LaunchDaemon (macOS) or system service (Linux) the box runs
// under as its own user.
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
Environment=PATH=%s
%sExecStart=%s %s --once
StandardOutput=append:%s
StandardError=append:%s
ProtectHome=yes
PrivateTmp=yes
NoNewPrivileges=yes
`, d.repo, p.opts.User, p.opts.User, d.repo, p.path, d.serviceEnv(), d.exe, d.command(), d.logPath(), d.logPath())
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
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
  <key>ProcessType</key><string>Background</string>
</dict>
</plist>
`, xmlText(d.label), u, u, xmlText(d.exe), d.command(), xmlText(d.repo), xmlText(p.path), d.plistEnv(),
		int(d.every.Seconds()), xmlText(d.logPath()), xmlText(d.logPath()))
}

// sq quotes s for sh.
func sq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// credentialDirs are what a box must not reach in another user's home
// (#227), relative to that home.
var credentialDirs = []string{".kube", ".aws", ".config/gcloud", ".azure", ".ssh", ".config/gh", "Library/Keychains"}

// script is the migration ADR 0014 describes, for the owner to review and
// run as root. It deletes nothing, and checks the boundary as the box user
// before the unit starts.
func (p *boxUserPlan) script() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	w("#!/bin/sh\n")
	w("# Generated by `kiln box install --user %s` for %s.\n", p.opts.User, p.src)
	w("# Nothing has been changed yet. Review every line, then run it as root:\n")
	w("#   sudo sh <this file>\n")
	w("# What and why: docs/adr/0014-boxes-run-as-their-own-user.md. It deletes nothing:\n")
	w("# your checkout stays where it is, and the old unit is moved aside, not removed.\n")
	w("set -eu\n\n")
	w("BOX_USER=%s\nBOX_HOME=%s\nOPERATOR=%s\nOPERATOR_UID=%s\nOPERATOR_HOME=%s\n",
		sq(p.opts.User), sq(p.boxHome), sq(p.opts.Operator), sq(strconv.Itoa(p.opts.OperatorUID)), sq(p.opts.OperatorHome))
	w("SRC=%s\nDEST=%s\nLABEL=%s\n\n", sq(p.src), sq(p.dest), sq(p.daemon.label))
	w("if [ \"$(id -u)\" != 0 ]; then echo \"review this script, then run it with sudo\" >&2; exit 1; fi\n\n")

	if p.goos == "linux" {
		p.linuxSteps(w)
	} else {
		p.darwinSteps(w)
	}
	return b.String()
}

func (p *boxUserPlan) darwinSteps(w func(string, ...any)) {
	w("# 1. The box user and its own group: a free id below 500, no shell, no password, hidden.\n")
	w("if ! dscl . -read \"/Users/$BOX_USER\" >/dev/null 2>&1; then\n")
	w("  id=400\n")
	w("  while dscl . -search /Users UniqueID \"$id\" | grep -q . || dscl . -search /Groups PrimaryGroupID \"$id\" | grep -q .; do\n")
	w("    id=$((id + 1))\n")
	w("    if [ \"$id\" -ge 500 ]; then echo \"no free id below 500\" >&2; exit 1; fi\n")
	w("  done\n")
	w("  dscl . -create \"/Groups/$BOX_USER\"\n")
	w("  dscl . -create \"/Groups/$BOX_USER\" PrimaryGroupID \"$id\"\n")
	w("  dscl . -create \"/Groups/$BOX_USER\" RealName \"Kiln box\"\n")
	w("  dscl . -create \"/Groups/$BOX_USER\" Password '*'\n")
	w("  dscl . -create \"/Users/$BOX_USER\"\n")
	w("  dscl . -create \"/Users/$BOX_USER\" UniqueID \"$id\"\n")
	w("  dscl . -create \"/Users/$BOX_USER\" PrimaryGroupID \"$id\"\n")
	w("  dscl . -create \"/Users/$BOX_USER\" UserShell /usr/bin/false\n")
	w("  dscl . -create \"/Users/$BOX_USER\" NFSHomeDirectory \"$BOX_HOME\"\n")
	w("  dscl . -create \"/Users/$BOX_USER\" RealName \"Kiln box\"\n")
	w("  dscl . -create \"/Users/$BOX_USER\" Password '*'\n")
	w("  dscl . -create \"/Users/$BOX_USER\" IsHidden 1\n")
	w("fi\n\n")
	p.homeSteps(w)
	w("dseditgroup -o edit -a \"$OPERATOR\" -t user \"$BOX_USER\"\n\n")
	w("# 3. Close your home to every other user (the macOS default is 0750, group staff).\n")
	w("chmod 700 \"$OPERATOR_HOME\"\n\n")
	p.boundarySteps(w, "sudo -u \"$BOX_USER\"")
	w("# 5. Stop this box's LaunchAgent, which runs as you, and keep its plist.\n")
	w("launchctl bootout \"gui/$OPERATOR_UID/$LABEL\" 2>/dev/null || true\n")
	w("if [ -f \"$OPERATOR_HOME/Library/LaunchAgents/$LABEL.plist\" ]; then\n")
	w("  mv \"$OPERATOR_HOME/Library/LaunchAgents/$LABEL.plist\" \"$OPERATOR_HOME/Library/LaunchAgents/$LABEL.plist.migrated\"\n")
	w("fi\n\n")
	w("# 6. The checkout, copied (your clone stays where it is).\n")
	w("if [ ! -e \"$DEST\" ]; then ditto \"$SRC\" \"$DEST\"; fi\n")
	p.checkoutSteps(w, "sudo -u \"$BOX_USER\"")
	p.credentialSteps(w)
	w("# 8. The LaunchDaemon: runs as the box user, at boot, with no login session.\n")
	w("UNIT=\"/Library/LaunchDaemons/$LABEL.plist\"\n")
	w("cat > \"$UNIT\" <<'KILN_UNIT'\n%sKILN_UNIT\n", p.unit())
	w("chown root:wheel \"$UNIT\"\nchmod 644 \"$UNIT\"\n")
	w("launchctl bootout \"system/$LABEL\" 2>/dev/null || true\n")
	w("launchctl bootstrap system \"$UNIT\"\n")
	w("echo \"$LABEL now runs as $BOX_USER in $DEST\"\n")
}

func (p *boxUserPlan) linuxSteps(w func(string, ...any)) {
	w("# 1. The box user and its own group: a system user, no shell, no password.\n")
	w("if ! id \"$BOX_USER\" >/dev/null 2>&1; then\n")
	w("  useradd --system --user-group --home-dir \"$BOX_HOME\" --create-home --shell /usr/sbin/nologin --comment \"Kiln box\" \"$BOX_USER\"\n")
	w("fi\n\n")
	p.homeSteps(w)
	w("usermod -a -G \"$BOX_USER\" \"$OPERATOR\"\n\n")
	w("# 3. Close your home to every other user.\n")
	w("chmod 700 \"$OPERATOR_HOME\"\n\n")
	p.boundarySteps(w, "runuser -u \"$BOX_USER\" --")
	w("# 5. Stop this box's user unit, which runs as you, and keep its files.\n")
	w("systemctl --machine=\"$OPERATOR@\" --user disable --now \"$LABEL.timer\" 2>/dev/null || true\n")
	w("for f in \"$OPERATOR_HOME/.config/systemd/user/$LABEL.timer\" \"$OPERATOR_HOME/.config/systemd/user/$LABEL.service\"; do\n")
	w("  if [ -f \"$f\" ]; then mv \"$f\" \"$f.migrated\"; fi\n")
	w("done\n\n")
	w("# 6. The checkout, copied (your clone stays where it is).\n")
	w("if [ ! -e \"$DEST\" ]; then cp -a \"$SRC\" \"$DEST\"; fi\n")
	p.checkoutSteps(w, "runuser -u \"$BOX_USER\" --")
	p.credentialSteps(w)
	w("# 8. The system unit: runs as the box user, with /home, /root and /run/user hidden.\n")
	w("cat > \"/etc/systemd/system/$LABEL.service\" <<'KILN_UNIT'\n%sKILN_UNIT\n", p.unit())
	w("cat > \"/etc/systemd/system/$LABEL.timer\" <<'KILN_UNIT'\n%sKILN_UNIT\n", p.daemon.timer())
	w("chmod 644 \"/etc/systemd/system/$LABEL.service\" \"/etc/systemd/system/$LABEL.timer\"\n")
	w("systemctl daemon-reload\n")
	w("systemctl enable --now \"$LABEL.timer\"\n")
	w("echo \"$LABEL now runs as $BOX_USER in $DEST\"\n")
}

func (p *boxUserPlan) homeSteps(w func(string, ...any)) {
	w("# 2. Its home, readable by you through its group; its keys readable by it alone.\n")
	w("mkdir -p \"$BOX_HOME/boxes\" \"$BOX_HOME/.config/kiln\"\n")
	w("chown \"$BOX_USER:$BOX_USER\" \"$BOX_HOME\" \"$BOX_HOME/boxes\" \"$BOX_HOME/.config\" \"$BOX_HOME/.config/kiln\"\n")
	w("chmod 750 \"$BOX_HOME\" \"$BOX_HOME/boxes\"\n")
	w("chmod 700 \"$BOX_HOME/.config\" \"$BOX_HOME/.config/kiln\"\n")
}

func (p *boxUserPlan) checkoutSteps(w func(string, ...any), as string) {
	w("chown -R \"$BOX_USER:$BOX_USER\" \"$DEST\"\n")
	w("%s git -C \"$DEST\" worktree prune\n", as)
	w("chmod -R u+rwX,g+rX,g-w,o-rwx \"$DEST\"\n")
	w("mkdir -p \"$DEST/.kiln\"\n")
	w("touch \"$DEST/.kiln/box.log\"\n")
	w("chown \"$BOX_USER:$BOX_USER\" \"$DEST/.kiln\" \"$DEST/.kiln/box.log\"\n")
	w("chmod 640 \"$DEST/.kiln/box.log\"\n\n")
}

func (p *boxUserPlan) credentialSteps(w func(string, ...any)) {
	w("# 7. Credential files the box refers to from your home, installed for the box user.\n")
	if len(p.installs) == 0 {
		w("# (none)\n")
	}
	for _, in := range p.installs {
		w("install -m 600 -o \"$BOX_USER\" -g \"$BOX_USER\" %s %s\n", sq(in[0]), sq(in[1]))
	}
	w("\n")
}

// boundarySteps checks, as the box user, that nothing of the operator's is
// reachable, before the unit is started.
func (p *boxUserPlan) boundarySteps(w func(string, ...any), as string) {
	w("# 4. The boundary, checked as the box user before anything of the box moves:\n")
	w("#    if it fails, the box keeps running as you, unchanged.\n")
	w("reachable=0\n")
	w("for p in %s; do\n", strings.Join(credentialDirs, " "))
	w("  if %s /bin/test -e \"$OPERATOR_HOME/$p\"; then echo \"$BOX_USER can reach $OPERATOR_HOME/$p\" >&2; reachable=1; fi\n", as)
	w("done\n")
	w("if %s /bin/ls \"$OPERATOR_HOME\" >/dev/null 2>&1; then echo \"$BOX_USER can list $OPERATOR_HOME\" >&2; reachable=1; fi\n", as)
	w("if [ \"$reachable\" != 0 ]; then echo \"stopping before $LABEL moves: fix the permissions above and run this again\" >&2; exit 1; fi\n\n")
}

// installAsUser is `kiln box install --user`: the script, never the change.
func (a *agent) installAsUser(ctx context.Context, io IO, o boxUserOptions, scriptPath string) error {
	p, err := newBoxUserPlan(a, o)
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	// The same unprivileged step a plain install takes, in your clone, so
	// the copy pushes over HTTPS with kiln's token (#193).
	if err := a.setUpPush(ctx, io); err != nil {
		return wrapExit(ExitConfig, err)
	}
	script := p.script()
	if scriptPath == "" {
		io.print(script)
		io.print("\n# Review the script above, save it, and run it with: sudo sh <file>\n")
		return nil
	}
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		return wrapExit(ExitError, err)
	}
	if err := os.Chmod(scriptPath, 0o600); err != nil {
		return wrapExit(ExitError, err)
	}
	io.printf("box %s moves to its own user %s (ADR 0014)\n", a.label, o.User)
	io.printf("  from   %s (left in place)\n", p.src)
	io.printf("  to     %s\n", p.dest)
	io.printf("  unit   %s\n", p.unitPath())
	for _, n := range p.notes {
		io.printf("  note   %s\n", n)
	}
	io.printf("\nkiln has changed nothing that needs root. Review the script, then run:\n  sudo sh %s\n", scriptPath)
	io.print("You can read its logs once you log in again (you are added to its group).\n")
	io.print("Then, as the box user, check the boundary: sudo -H -u " + o.User + " " + a.exe + " doctor --dir " + p.dest + "\n")
	return nil
}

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
