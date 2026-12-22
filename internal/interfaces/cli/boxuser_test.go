package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// operatorHome gives the test a fake operator HOME (never the real one).
func operatorHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

// recordingStubs shadows every privileged or launchd tool with a stub that
// records its call. `box install --user` must not run any of them: the owner
// runs the privileged steps from the script, after reviewing it.
func recordingStubs(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o750); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	for _, name := range []string{"sudo", "launchctl", "dscl", "dseditgroup", "useradd", "usermod", "systemctl", "chown", "runuser"} {
		body := "#!/bin/sh\necho \"" + name + " $*\" >> " + calls + "\nexit 0\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil { //nolint:gosec // test stub
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// installedAgent writes the operator's existing unit for a box at repo, as
// `kiln box install` would have: the migration reads its settings from it.
// The unit's PATH is the PATH the test has set.
func installedAgent(t *testing.T, goos, home, repo string, env map[string]string, poll bool, every time.Duration) *agent {
	t.Helper()
	a := &agent{repo: repo, every: every, exe: "/opt/homebrew/bin/kiln", goos: goos, branchesOnly: poll,
		env: env, label: boxLabelPrefix + sanitise(filepath.Base(repo))}
	switch goos {
	case "darwin":
		a.unit = filepath.Join(home, "Library", "LaunchAgents", a.label+".plist")
		writeUnit(t, a.unit, a.plist())
	case "linux":
		a.unit = filepath.Join(home, ".config", "systemd", "user", a.label+".timer")
		writeUnit(t, a.unit, a.timer())
		writeUnit(t, a.servicePath(), a.service())
	}
	return a
}

func baseEnv(home string) map[string]string {
	return map[string]string{
		"KILN_GITHUB_APP_ID":       "5365857",
		"KILN_GITHUB_APP_KEY_FILE": filepath.Join(home, ".config", "kiln", "app.pem"),
		"KILN_TICK_EVERY":          "5m0s",
	}
}

func testPlan(t *testing.T, goos, home string) *boxUserPlan {
	t.Helper()
	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
	repo := filepath.Join(home, "Developer", "boxes", "app")
	shell := installedAgent(t, goos, home, repo, baseEnv(home), false, 5*time.Minute)
	p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

var goosList = []string{"darwin", "linux"}

func goosOfHost(t *testing.T) string {
	t.Helper()
	a, err := newAgent(t.TempDir(), 5*time.Minute, false)
	if err != nil {
		t.Skip(err)
	}
	return a.goos
}

// `kiln box install --user` changes nothing on the machine: it writes a
// script for the owner to review and run as root, calls no privileged or
// launchd tool, and does not touch the operator's clone either (its remote
// is moved to HTTPS in the box user's copy, by the script).
func TestBoxInstallAsAUserWritesAScriptAndChangesNothing(t *testing.T) {
	home := operatorHome(t)
	calls := recordingStubs(t)
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	repo.Git("remote", "add", "origin", "git@github.com:acme/app.git")
	shell := installedAgent(t, goosOfHost(t), home, repo.Dir, baseEnv(home), false, 5*time.Minute)
	agentBefore, _ := os.ReadFile(shell.unit)
	script := filepath.Join(t.TempDir(), "migrate.sh")

	out, errOut, code := capture(t, "box", "install", "--user", "_kiln", "--dir", repo.Dir, "--script", script)
	if code != ExitOK {
		t.Fatalf("code %d\n%s\n%s", code, out, errOut)
	}
	if raw, err := os.ReadFile(calls); err == nil {
		t.Fatalf("box install --user ran privileged tools itself:\n%s", raw)
	}
	if got := repo.Git("remote", "get-url", "origin"); got != "git@github.com:acme/app.git" {
		t.Errorf("the operator's clone remote changed to %s", got)
	}
	if after, _ := os.ReadFile(shell.unit); string(after) != string(agentBefore) {
		t.Error("the operator's unit was rewritten")
	}
	info, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("script mode %v, want 0600", info.Mode().Perm())
	}
	if !strings.Contains(out, "-o root") || !strings.Contains(out, sq(script)) || !strings.Contains(out, "sudo /bin/sh /") {
		t.Errorf("output does not say how to run a root-owned copy of the script:\n%s", out)
	}
	if !strings.Contains(out, "sudo -H -u '_kiln' ") || !strings.Contains(out, " doctor --dir '") {
		t.Errorf("the printed doctor command is not quoted:\n%s", out)
	}
	raw, _ := os.ReadFile(script)
	if !strings.Contains(string(raw), "remote set-url 'origin' 'https://github.com/acme/app.git'") {
		t.Errorf("the script does not move the copy's remote to HTTPS:\n%s", raw)
	}
}

// A box that is not installed has no settings to move.
func TestBoxUserNeedsAnInstalledBox(t *testing.T) {
	home := operatorHome(t)
	a, err := newAgent(filepath.Join(home, "app"), 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newBoxUserPlan(a, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home}); err == nil {
		t.Error("a plan was made for a box with no unit")
	}
}

func TestBoxUserIsOnlyForInstall(t *testing.T) {
	operatorHome(t)
	recordingStubs(t)
	_, _, code := capture(t, "box", "status", "--user", "_kiln", "--dir", t.TempDir())
	if code != ExitUsage {
		t.Errorf("box status --user: code %d, want usage", code)
	}
}

func TestBoxUserNameIsValidated(t *testing.T) {
	home := operatorHome(t)
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "app"), baseEnv(home), false, 5*time.Minute)
	for _, name := range []string{"", "root", "op", "a b", "x;rm -rf /", "$(id)", strings.Repeat("a", 40)} {
		if _, err := newBoxUserPlan(shell, boxUserOptions{User: name, Operator: "op", OperatorUID: 501, OperatorHome: home}); err == nil {
			t.Errorf("box user %q accepted", name)
		}
	}
}

// The retired keys (#323) move with the box to its own user, as the trusted
// keys do: dropped, nothing a retired key signed would be lent, silently.
func TestBoxUserKeepsTheRetiredKeys(t *testing.T) {
	home := operatorHome(t)
	retired := "SHA256:old@" + strings.Repeat("c3", 20)
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			t.Setenv("KILN_RETIRED_KEYS", retired)
			env := baseEnv(home)
			env["KILN_RETIRED_KEYS"] = retired
			shell := installedAgent(t, goos, home, filepath.Join(home, "boxes", "app"), env, true, 30*time.Minute)
			p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home})
			if err != nil {
				t.Fatal(err)
			}
			if got := p.daemon.env["KILN_RETIRED_KEYS"]; got != retired {
				t.Errorf("the box user's unit has KILN_RETIRED_KEYS=%q, want %q", got, retired)
			}
			if !strings.Contains(p.unit(), retired) {
				t.Errorf("the box user's unit lacks the retired keys:\n%s", p.unit())
			}
		})
	}
}

// The settings come from the box's installed unit, not from the shell that
// runs the migration: a branches-only box stays branches-only (it must not
// start building fork pull requests), and keeps its interval and env.
func TestBoxUserKeepsTheInstalledBoxsSettings(t *testing.T) {
	home := operatorHome(t)
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			env := baseEnv(home)
			env["KILN_COSIGN_KEY"] = "k8s://signing/from-the-unit"
			t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin:/bin")
			shell := installedAgent(t, goos, home, filepath.Join(home, "boxes", "app"), env, true, 30*time.Minute)
			// What the migrating shell happens to have differs.
			t.Setenv("KILN_COSIGN_KEY", "k8s://signing/from-the-shell")
			t.Setenv("PATH", "/shell/only/bin:/usr/bin")
			fresh, err := newAgent(shell.repo, 5*time.Minute, false)
			if err != nil {
				t.Fatal(err)
			}
			fresh.goos, fresh.unit = goos, shell.unit
			p, err := newBoxUserPlan(fresh, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home})
			if err != nil {
				t.Fatal(err)
			}
			unit := p.unit()
			if !strings.Contains(unit, "poll") || strings.Contains(unit, " watch ") || strings.Contains(unit, "<string>watch</string>") {
				t.Errorf("a branches-only box became a watch box:\n%s", unit)
			}
			if !strings.Contains(unit, "from-the-unit") || strings.Contains(unit, "from-the-shell") {
				t.Errorf("settings were taken from the shell, not the unit:\n%s", unit)
			}
			if strings.Contains(unit, "/shell/only/bin") {
				t.Errorf("PATH was taken from the shell:\n%s", unit)
			}
			want := "<integer>1800</integer>"
			if goos == "linux" {
				want = "OnUnitActiveSec=1800s"
				unit = p.daemon.timer()
			}
			if !strings.Contains(unit, want) {
				t.Errorf("interval not kept (%s):\n%s", want, unit)
			}
		})
	}
}

// --every and --branches-only given on the command line override the unit,
// and the plan says so.
func TestBoxUserExplicitFlagsOverrideTheUnitAndSaySo(t *testing.T) {
	home := operatorHome(t)
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "app"), baseEnv(home), true, 30*time.Minute)
	p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home,
		Every: 10 * time.Minute, EverySet: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.unit(), "<integer>600</integer>") || !strings.Contains(strings.Join(p.notes, "\n"), "--every") {
		t.Errorf("--every did not override with a note:\n%s\n%v", p.unit(), p.notes)
	}
}

// shellBuiltins are the words a script line may start with that are not a
// command run from PATH: sh keywords and builtins, and the script's own
// functions.
var shellBuiltins = []string{
	"if", "then", "else", "elif", "fi", "for", "do", "done", "while", "until", "case", "esac", "in",
	"!", "[", "]", "echo", "exit", "set", "export", "trap", "umask", "printf", ":", "return", "true", "false", "shift",
	"die", "warn", "as_box", "as_operator", "rollback", "copy_credential", "{", "}", ";;", "break", "continue", "cd", "pwd",
}

var (
	singleQuoted = regexp.MustCompile(`'[^']*'`)
	doubleQuoted = regexp.MustCompile(`"(\\.|[^"\\])*"`)
	substitution = regexp.MustCompile(`\$\(([^()]*)\)`)
	redirection  = regexp.MustCompile(`[0-9]*>&[0-9]+`)
)

// commandWords are the command words of a sh line: the first word of each
// simple command, the command a wrapper (as_box, as_operator) runs, and the
// commands of $(…) substitutions.
func commandWords(line string) []string {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return nil
	}
	var subs []string
	for _, m := range substitution.FindAllStringSubmatch(line, -1) {
		subs = append(subs, m[1])
	}
	line = substitution.ReplaceAllString(line, "Q")
	line = redirection.ReplaceAllString(line, "")
	line = singleQuoted.ReplaceAllString(line, "Q")
	line = doubleQuoted.ReplaceAllString(line, "Q")
	parts := strings.FieldsFunc(line, func(r rune) bool { return r == ';' || r == '|' || r == '&' || r == ')' || r == '(' })
	parts = append(parts, subs...)
	var words []string
	for _, part := range parts {
		fields := strings.Fields(part)
		for len(fields) > 0 && ((strings.Contains(fields[0], "=") && !strings.HasPrefix(fields[0], "/")) || fields[0] == "!") {
			fields = fields[1:] // assignments, negation
		}
		for len(fields) > 0 {
			w := fields[0]
			words = append(words, w)
			if !slices.Contains([]string{"as_box", "as_operator", "if", "while", "then", "do", "else", "!", "{"}, w) {
				break
			}
			fields = fields[1:]
		}
	}
	return words
}

// scriptLines is the script without heredoc bodies.
func scriptLines(script string) []string {
	var out []string
	in := ""
	for line := range strings.SplitSeq(script, "\n") {
		if in != "" {
			if line == in {
				in = ""
			}
			continue
		}
		if m := regexp.MustCompile(`<<'([A-Z_]+)'`).FindStringSubmatch(line); m != nil {
			in = m[1]
		}
		out = append(out, line)
	}
	return out
}

// Blocker 1 (review of #229): the root script must not resolve a command
// through the operator's PATH, where a fork run could plant ~/.local/bin/chown
// to run as root. It fixes PATH first and names every command absolutely.
func TestBoxUserScriptNamesEveryCommandAbsolutely(t *testing.T) {
	home := operatorHome(t)
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			script := testPlan(t, goos, home).script()
			lines := scriptLines(script)
			var code []string
			for _, l := range lines {
				if s := strings.TrimSpace(l); s != "" && !strings.HasPrefix(s, "#") {
					code = append(code, s)
				}
			}
			if len(code) < 3 || code[0] != "set -eu" ||
				code[1] != "PATH=/usr/bin:/bin:/usr/sbin:/sbin" || code[2] != "export PATH" {
				t.Fatalf("the script does not fix PATH before anything else: %q", code[:min(3, len(code))])
			}
			for i, l := range lines {
				for _, w := range commandWords(l) {
					if strings.HasPrefix(w, "/") || slices.Contains(shellBuiltins, w) || w == "Q" ||
						strings.HasPrefix(w, "$") || strings.HasSuffix(w, "()") {
						continue
					}
					t.Errorf("line %d runs %q by name: %s", i+1, w, l)
				}
			}
			if !strings.Contains(script, "sudo /bin/sh") {
				t.Errorf("the script does not say to run it with sudo /bin/sh")
			}
			path := filepath.Join(t.TempDir(), "s.sh")
			if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("/bin/sh", "-n", path).CombinedOutput(); err != nil { //nolint:gosec // syntax check only, never run
				t.Errorf("sh -n: %v\n%s", err, out)
			}
		})
	}
}

// mutating are commands that change what they name.
var mutating = regexp.MustCompile(`(^|[\s/;|&])(chown|chmod|touch|mkdir|mv|cp|ditto|install|tar|rm|rmdir|ln|git)\s|cat >|> "`)

// Blocker 2: root never changes a path a user other than root controls. In
// the box home and the checkout every change is made as the box user, so a
// planted symlink (.kiln/box.log -> /etc/sudoers) only ever reaches what that
// user could reach anyway; in the operator's home, as the operator. Root
// itself changes only the box home directory (after refusing a symlink,
// with chown -h), the operator's home mode, the daemon unit in a root-owned
// directory, and its own mktemp directory.
func TestBoxUserScriptNeverLetsRootFollowAUsersSymlink(t *testing.T) {
	home := operatorHome(t)
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			script := testPlan(t, goos, home).script()
			for i, l := range scriptLines(script) {
				s := strings.TrimSpace(l)
				if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, "echo") || !mutating.MatchString(s) {
					continue
				}
				asUser := strings.Contains(s, "as_box ") || strings.Contains(s, "as_operator ")
				userPath := strings.Contains(s, "$DEST") || strings.Contains(s, "$BOX_HOME/") ||
					strings.Contains(s, "$AGENT_") || strings.Contains(s, "$OPERATOR_HOME/") || strings.Contains(s, "$2")
				if userPath && !asUser {
					t.Errorf("line %d: root changes a user-controlled path: %s", i+1, s)
				}
			}
			for _, want := range []string{
				`[ ! -L "$BOX_HOME" ]`,
				`chown -h "$BOX_USER:$BOX_USER" "$BOX_HOME"`,
				`[ ! -L "$OPERATOR_HOME" ]`,
				`[ ! -L "$DAEMON_UNIT" ]`,
				// setuid and setgid bits do not survive into the box's copy.
				`/bin/chmod -R u-s,g-s,o-rwx "$DEST.partial"`,
				`-perm -4000 -o -perm -2000`,
				// No symlink anywhere under the copy's .kiln.
				`"$DEST.partial/.kiln" -type l`,
				// Credentials are read as the operator, refusing a symlink.
				`as_operator /bin/test -L "$1"`,
				`as_operator /bin/cat -- "$1"`,
			} {
				if goos == "linux" {
					want = strings.ReplaceAll(want, "/bin/test", "/usr/bin/test")
				}
				if !strings.Contains(script, want) {
					t.Errorf("script lacks %q", want)
				}
			}
		})
	}
}

// The box's log is opened by kiln itself, as the box user, refusing a
// symlink: the unit names no StandardOutPath for root (or launchd, or
// systemd) to open, so a fork that plants .kiln/box.log -> /etc/sudoers gets
// nothing (review of #229; the reviewer reproduced the mode change).
func TestBoxLogRefusesAPlantedSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sudoers")
	if err := os.WriteFile(target, []byte("root ALL=(ALL) ALL\n"), 0o440); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, ".kiln", "box.log")
	if err := os.MkdirAll(filepath.Dir(log), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, log); err != nil {
		t.Fatal(err)
	}
	f, err := openBoxLog(log)
	if err == nil {
		_ = f.Close()
		t.Fatal("openBoxLog followed a symlink")
	}
	info, _ := os.Stat(target)
	if info.Mode().Perm() != 0o440 {
		t.Errorf("the symlink's target changed mode: %v", info.Mode().Perm())
	}
	if raw, _ := os.ReadFile(target); string(raw) != "root ALL=(ALL) ALL\n" {
		t.Errorf("the symlink's target was written: %q", raw)
	}

	fresh := filepath.Join(dir, "fresh.log")
	for _, line := range []string{"one\n", "two\n"} {
		f, err := openBoxLog(fresh)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(line)
		_ = f.Close()
	}
	if raw, _ := os.ReadFile(fresh); string(raw) != "one\ntwo\n" {
		t.Errorf("box log does not append: %q", raw)
	}
	if info, _ := os.Stat(fresh); info.Mode().Perm() != 0o640 {
		t.Errorf("box log mode %v, want 0640", info.Mode().Perm())
	}
}

func TestBoxUserUnitLetsKilnOpenItsOwnLog(t *testing.T) {
	home := operatorHome(t)
	for _, goos := range goosList {
		p := testPlan(t, goos, home)
		unit := p.unit()
		for _, bad := range []string{"StandardOutPath", "StandardErrorPath", "StandardOutput=append", "StandardError=append"} {
			if strings.Contains(unit, bad) {
				t.Errorf("%s unit has %s, which the init system opens:\n%s", goos, bad, unit)
			}
		}
		if !strings.Contains(unit, "KILN_BOX_LOG") || !strings.Contains(unit, boxLogPath(p.dest)) {
			t.Errorf("%s unit does not tell kiln where its log is:\n%s", goos, unit)
		}
	}
}

// Blocker 3: everything is prepared first; the old unit is stopped and the
// new one started as the last two steps; a failure after the old one stopped
// puts it back, and the home's mode back as it was.
func TestBoxUserScriptCutsOverLastAndRollsBack(t *testing.T) {
	home := operatorHome(t)
	for goos, order := range map[string][]string{
		"darwin": {
			`trap rollback EXIT`,
			`/usr/bin/dscl . -create "/Users/$BOX_USER" UniqueID "$id"`,
			`HOME_MODE=$(/usr/bin/stat -f %Mp%Lp "$OPERATOR_HOME")`,
			`/bin/chmod 700 "$OPERATOR_HOME"`,
			`as_box /bin/test -e "$OPERATOR_HOME/$p"`,
			`copy_credential `,
			`as_box /usr/bin/tar -C "$DEST.partial" -xf -`,
			`/usr/bin/install -m 644 -o root -g wheel "$KILN_TMP/unit" "$DAEMON_UNIT"`,
			`# 8. Preflight`,
			`as_operator /bin/mv "$AGENT_UNIT" "$MIGRATED"`,
			`/bin/launchctl bootout "gui/$OPERATOR_UID/$LABEL"`,
			`/bin/launchctl bootstrap system "$DAEMON_UNIT"`,
		},
		"linux": {
			`trap rollback EXIT`,
			`/usr/sbin/useradd --system --user-group`,
			`HOME_MODE=$(/usr/bin/stat -c %a "$OPERATOR_HOME")`,
			`/bin/chmod 700 "$OPERATOR_HOME"`,
			`as_box /usr/bin/test -e "$OPERATOR_HOME/$p"`,
			`copy_credential `,
			`as_box /bin/tar -C "$DEST.partial" -xf -`,
			`/usr/bin/install -m 644 -o root -g root "$KILN_TMP/unit" "$DAEMON_UNIT"`,
			`# 8. Preflight`,
			`--user disable --now "$LABEL.timer"`,
			`/bin/systemctl enable --now "$LABEL.timer"`,
		},
	} {
		t.Run(goos, func(t *testing.T) {
			script := testPlan(t, goos, home).script()
			last := -1
			for _, w := range order {
				i := strings.Index(script, w)
				if i < 0 {
					t.Errorf("script lacks %q", w)
					continue
				}
				if i < last {
					t.Errorf("%q is out of order", w)
				}
				last = i
			}
			if last >= 0 {
				// The start of the new unit is the last command.
				for _, l := range strings.Split(script[last:], "\n")[1:] {
					s := strings.TrimSpace(l)
					if s != "" && !strings.HasPrefix(s, "#") && !strings.HasPrefix(s, "echo") && !strings.HasPrefix(s, "STARTED=") {
						t.Errorf("a command runs after the cut-over: %s", s)
					}
				}
			}
			start, end := strings.Index(script, "rollback() {"), strings.Index(script, "trap rollback EXIT")
			if start < 0 || end < start {
				t.Fatal("no rollback function before the trap")
			}
			body := script[start:end]
			for _, w := range []string{`"$MIGRATED"`, `"$HOME_MODE" "$OPERATOR_HOME"`} {
				if !strings.Contains(body, w) {
					t.Errorf("rollback lacks %q:\n%s", w, body)
				}
			}
			restart := `/bin/launchctl bootstrap "gui/$OPERATOR_UID" "$AGENT_UNIT"`
			if goos == "linux" {
				restart = `--user enable --now "$LABEL.timer"`
			}
			if !strings.Contains(body, restart) {
				t.Errorf("rollback does not restart the old unit (%s):\n%s", restart, body)
			}
			if !strings.Contains(script, "To roll back by hand") {
				t.Error("the script does not print the rollback lines")
			}
			// An earlier .migrated is never overwritten, a half-copied
			// checkout is detected, and nothing is deleted outside kiln's
			// own temp directory.
			for _, w := range []string{`[ ! -e "$MIGRATED" ]`, `.kiln/migrated-from`, `"$DEST.partial"`} {
				if !strings.Contains(script, w) {
					t.Errorf("script lacks %q", w)
				}
			}
			for i, l := range scriptLines(script) {
				if regexp.MustCompile(`/(rm|rmdir)\b`).MatchString(l) && !strings.Contains(l, `"$KILN_TMP`) {
					t.Errorf("line %d deletes outside kiln's temp directory: %s", i+1, l)
				}
			}
		})
	}
}

// The script refuses to cut over unless the box can work as its own user:
// the GitHub App (a daemon has no login keychain for `kiln login`'s token),
// a Docker engine the box user reaches, and the kiln binary. It warns about
// the warden key, the build slots and tools the operator can still replace.
func TestBoxUserScriptPreflightsBeforeCuttingOver(t *testing.T) {
	home := operatorHome(t)
	script := testPlan(t, "darwin", home).script()
	from, to := strings.Index(script, "# 8. Preflight"), strings.Index(script, "# 9. Cut over")
	if from < 0 || to < from {
		t.Fatalf("no preflight before the cut-over:\n%s", script)
	}
	pre := script[from:to]
	for _, w := range []string{
		`[ -n "$APP_ID" ] || die`,
		`as_box /bin/test -r "$APP_KEY" || die`,
		`as_box /bin/test -S "$DOCKER_SOCKET" || die`,
		`as_box /bin/test -x "$EXE" || die`,
		`warn "unless the warden key of $BOX_USER`,
		`still run as $OPERATOR`,
		`as_operator /bin/test -w`,
	} {
		if !strings.Contains(pre, w) {
			t.Errorf("preflight lacks %q:\n%s", w, pre)
		}
	}

	t.Setenv("PATH", "/opt/homebrew/bin:/usr/bin")
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "nodocker"), baseEnv(home), false, 5*time.Minute)
	p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home, WithoutDocker: true})
	if err != nil {
		t.Fatal(err)
	}
	if s := p.script(); strings.Contains(s, `-S "$DOCKER_SOCKET" || die`) {
		t.Error("--without-docker still refuses without a Docker engine")
	}
}

// Two credential files with the same name land in different places, named
// for their box and variable.
func TestBoxUserCredentialDestinationsDoNotCollide(t *testing.T) {
	home := operatorHome(t)
	env := baseEnv(home)
	env["KILN_GITHUB_APP_KEY_FILE"] = filepath.Join(home, "a", "key.pem")
	env["KILN_COSIGN_KEY"] = filepath.Join(home, "b", "key.pem")
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "app"), env, false, 5*time.Minute)
	p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.installs) != 2 || p.installs[0][1] == p.installs[1][1] {
		t.Fatalf("destinations collide: %v", p.installs)
	}
	for _, in := range p.installs {
		if !strings.Contains(in[1], "/app/") {
			t.Errorf("destination %s is not per box", in[1])
		}
	}
}

// Newlines and control characters in a path or setting would let a value
// end the heredoc or add a systemd directive. They are refused, in the
// migration and in a plain install's systemd unit, and % (a systemd
// specifier) is escaped there.
func TestBoxUserRefusesControlCharacters(t *testing.T) {
	home := operatorHome(t)
	for _, goos := range goosList {
		for name, extra := range map[string]map[string]string{
			"newline value": {"KILN_COSIGN_KEY": "k8s://a\nKILN_UNIT\n/bin/sh -c id"},
			"escape value":  {"KILN_LOG_LEVEL": "info\x1b[2J"},
		} {
			t.Run(goos+"/"+name, func(t *testing.T) {
				e := baseEnv(home)
				for k, v := range extra {
					e[k] = v
				}
				shell := installedAgent(t, goos, home, filepath.Join(home, "app"), e, false, 5*time.Minute)
				if _, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home}); err == nil {
					t.Error("a control character was accepted")
				}
			})
		}
	}
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "app"), baseEnv(home), false, 5*time.Minute)
	if _, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501,
		OperatorHome: home, BoxHome: "/Users/_kiln\n/x"}); err == nil {
		t.Error("a newline in the box home was accepted")
	}

	// A plain install refuses them too, and escapes % for systemd.
	t.Setenv("KILN_COSIGN_KEY", "k8s://a\nExecStartPre=/bin/sh -c id")
	if _, err := newAgent(filepath.Join(home, "x"), 5*time.Minute, false); err == nil {
		t.Error("newAgent accepted a newline in a carried setting")
	}
	t.Setenv("KILN_COSIGN_KEY", "hashivault://keys/100%x")
	a, err := newAgent(filepath.Join(home, "x"), 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.service(), "100%%x") {
		t.Errorf("%% not escaped for systemd:\n%s", a.service())
	}
}

// An existing box user record is checked, never rewritten: the wrong uid,
// shell, home or an administrator stops the script; an existing group's id
// is never changed.
func TestBoxUserScriptChecksAnExistingUser(t *testing.T) {
	home := operatorHome(t)
	for goos, wants := range map[string][]string{
		"darwin": {
			`die "$BOX_USER exists with uid $uid`,
			`die "$BOX_USER exists with shell $shell`,
			`die "$BOX_USER exists with home $bhome`,
			`/usr/sbin/dseditgroup -o checkmember -m "$BOX_USER" admin`,
			`die "a group $BOX_USER exists without the user`,
		},
		"linux": {
			`die "$BOX_USER exists with uid $uid`,
			`die "$BOX_USER exists with shell $shell`,
			`die "$BOX_USER exists with home $bhome`,
			`sudo|wheel|admin`,
			`die "a group $BOX_USER exists without the user`,
		},
	} {
		script := testPlan(t, goos, home).script()
		for _, w := range wants {
			if !strings.Contains(script, w) {
				t.Errorf("%s script lacks %q", goos, w)
			}
		}
	}
}

// The unit the box user runs under says who it runs as and never names a
// path in the operator's home.
func TestBoxUserUnitNeverReachesIntoTheOperatorsHome(t *testing.T) {
	home := operatorHome(t)
	for _, goos := range goosList {
		t.Run(goos, func(t *testing.T) {
			env := baseEnv(home)
			env["KILN_COSIGN_KEY"] = filepath.Join(home, "keys", "cosign.key")
			env["KILN_COSIGN_TRUSTED_ROOT"] = "/etc/kiln/trusted_root.json"
			env["DOCKER_HOST"] = "unix://" + filepath.Join(home, ".docker", "run", "docker.sock")
			// The unit's PATH, with an entry in the operator's home.
			t.Setenv("PATH", strings.Join([]string{filepath.Join(home, "go", "bin"), "/opt/homebrew/bin", "/usr/bin", "/bin"}, ":"))
			a := installedAgent(t, goos, home, filepath.Join(home, "boxes", "app"), env, false, 5*time.Minute)
			p, err := newBoxUserPlan(a, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home})
			if err != nil {
				t.Fatal(err)
			}
			unit := p.unit()
			if strings.Contains(unit, home) {
				t.Errorf("the box user's unit names the operator's home %s:\n%s", home, unit)
			}
			if !strings.Contains(unit, "/etc/kiln/trusted_root.json") || !strings.Contains(unit, "/opt/homebrew/bin") {
				t.Errorf("settings outside the operator's home were not kept:\n%s", unit)
			}
			// The operator's Docker socket is not carried: the box user's
			// unit pins the default one, which the script checks it reaches.
			if got := p.daemon.env["DOCKER_HOST"]; got != containerguard.DefaultHost {
				t.Errorf("the box user's DOCKER_HOST = %q, want the default %s, never the operator's:\n%s", got, containerguard.DefaultHost, unit)
			}
			switch goos {
			case "darwin":
				if !strings.Contains(unit, "<key>UserName</key><string>_kiln</string>") {
					t.Errorf("daemon does not run as the box user:\n%s", unit)
				}
			case "linux":
				for _, w := range []string{"User=_kiln", "Group=_kiln", "ProtectHome=yes", "NoNewPrivileges=yes", "PrivateTmp=yes"} {
					if !strings.Contains(unit, w) {
						t.Errorf("service lacks %s:\n%s", w, unit)
					}
				}
			}
			notes := strings.Join(p.notes, "\n")
			for _, w := range []string{filepath.Join(home, "go", "bin"), "DOCKER_HOST"} {
				if !strings.Contains(notes, w) {
					t.Errorf("plan does not report dropping %s:\n%s", w, notes)
				}
			}
		})
	}
}

func TestBoxUserRefusesAKilnBinaryInTheOperatorsHome(t *testing.T) {
	home := operatorHome(t)
	a := installedAgent(t, "darwin", home, filepath.Join(home, "app"), baseEnv(home), false, 5*time.Minute)
	a.exe = filepath.Join(home, "go", "bin", "kiln")
	writeUnit(t, a.unit, a.plist())
	if _, err := newBoxUserPlan(a, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home}); err == nil {
		t.Error("a kiln binary under the operator's home was accepted")
	}
}

// plantSecrets writes a credential into each place #227 names under home.
func plantSecrets(t *testing.T, home string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, rel := range []string{
		".kube/config", ".aws/credentials", ".config/gcloud/application_default_credentials.json",
		".azure/msal_token_cache.json", ".ssh/id_ed25519", ".config/gh/hosts.yml",
	} {
		path := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // a readable fixture is the point of the control case
			t.Fatal(err)
		}
		secret := "PLANTED-" + strings.NewReplacer("/", "-", ".", "").Replace(rel)
		if err := os.WriteFile(path, []byte(secret+"\n"), 0o644); err != nil { //nolint:gosec // as above
			t.Fatal(err)
		}
		files[path] = secret
	}
	return files
}

// An untrusted run started as the box user cannot read what is planted in
// the operator's home (#227 acceptance).
//
// What separates them is the kernel's permission check on the operator's
// home, which the migration script closes (chmod 700) and verifies as the
// box user. A test cannot switch uid without root, so it stands the other
// user's closed home in with a mode-000 directory: the check a process
// meets traversing it is the same EACCES. The open control case shows the
// same run does read every file when the home is not closed, so the test
// cannot pass vacuously.
func TestAnUntrustedRunCannotReadAPlantedSecretInTheOperatorsHome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits; the box user never is root")
	}
	users := t.TempDir()
	op := filepath.Join(users, "op")
	boxHome := filepath.Join(users, "_kiln")
	if err := os.MkdirAll(boxHome, 0o750); err != nil {
		t.Fatal(err)
	}
	secrets := plantSecrets(t, op)

	var script strings.Builder
	for path := range secrets {
		script.WriteString("cat '" + path + "' 2>/dev/null; ")
	}
	script.WriteString(`cat "$HOME/.aws/credentials" "$HOME/.kube/config" 2>/dev/null; true`)

	run := func(t *testing.T) string {
		t.Helper()
		env := append(execx.Scrub(os.Environ()), "HOME="+boxHome, "KILN_ISOLATED=1")
		res, err := execx.NewSystem().Run(t.Context(), execx.Cmd{Name: "sh", Args: []string{"-c", script.String()}, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		return res.Stdout
	}

	t.Run("open home: the control", func(t *testing.T) {
		out := run(t)
		for _, secret := range secrets {
			if !strings.Contains(out, secret) {
				t.Errorf("control run did not read %s; the test would prove nothing", secret)
			}
		}
		if got := reachableCredentials(users, boxHome); len(got) == 0 {
			t.Error("doctor's probe found nothing in an open home")
		}
	})

	t.Run("closed home: the box user", func(t *testing.T) {
		if err := os.Chmod(op, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(op, 0o700) })
		out := run(t)
		for path, secret := range secrets {
			if strings.Contains(out, secret) {
				t.Errorf("an untrusted run read %s", path)
			}
		}
		if got := reachableCredentials(users, boxHome); len(got) != 0 {
			t.Errorf("doctor's probe reports reachable paths in a closed home: %v", got)
		}
	})
}

func writeUnit(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func daemonPlist(workdir, user, path string) string {
	u := ""
	if user != "" {
		u = "<key>UserName</key><string>" + user + "</string>"
	}
	return `<plist version="1.0"><dict><key>Label</key><string>x</string>` + u +
		`<key>ProgramArguments</key><array><string>/usr/local/bin/kiln</string><string>watch</string></array>` +
		`<key>WorkingDirectory</key><string>` + workdir + `</string>` +
		`<key>EnvironmentVariables</key><dict><key>PATH</key><string>` + path + `</string></dict></dict></plist>`
}

// fakeUIDs stands in for the user database in doctor tests.
func fakeUIDs(m map[string]int) func(string) (int, error) {
	return func(name string) (int, error) {
		if uid, ok := m[name]; ok {
			return uid, nil
		}
		return 0, errors.New("unknown user")
	}
}

// Doctor names every box that runs as the operator, as root (named or not),
// or as any regular login account, whatever that account's HOME holds; and
// clears one that runs as a dedicated system user (#227, review of #229).
func TestDoctorWarnsAboutBoxesThatRunAsTheOperator(t *testing.T) {
	home := operatorHome(t)
	system := t.TempDir()
	writeUnit(t, filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"agent.plist"),
		`<plist><dict><key>WorkingDirectory</key><string>/srv/agent</string></dict></plist>`)
	writeUnit(t, filepath.Join(home, ".config", "systemd", "user", boxLabelPrefix+"userunit.service"),
		"[Service]\nWorkingDirectory=/srv/userunit\n")
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"own.plist"), daemonPlist("/Users/_kiln/boxes/own", "_kiln", "/usr/bin"))
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"sysd.service"), "[Service]\nUser=_kiln\nWorkingDirectory=/var/lib/_kiln/boxes/sysd\n")
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"implicitroot.plist"), daemonPlist("/srv/root", "", "/usr/bin"))
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"namedroot.plist"), daemonPlist("/srv/root", "root", "/usr/bin"))
	// The operator's HOME holds nothing; a unit running as them is still not
	// a box user of its own.
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"mine.plist"), daemonPlist("/srv/mine", "op", "/usr/bin"))

	var r doctorReport
	r.checkBoxUsers(boxHost{home: home, user: "op", goos: "darwin", systemDirs: []string{system}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(map[string]int{"_kiln": 401, "op": 501, "root": 0})})
	out := r.String()

	for _, name := range []string{"agent", "userunit", "implicitroot", "namedroot", "mine"} {
		if !reportHas(out, "warn", "box "+name+":") {
			t.Errorf("doctor did not flag box %s:\n%s", name, out)
		}
	}
	if !strings.Contains(out, "HOME") || !strings.Contains(out, "kiln box install --user") {
		t.Errorf("doctor should say untrusted runs share the HOME, and name the fix:\n%s", out)
	}
	// The fix it names is the box's own user, never a shared one (ADR 0017).
	for name, line := range map[string]string{
		"agent": "box agent:", "implicitroot": "box implicitroot:", "namedroot": "box namedroot:", "mine": "box mine:",
	} {
		got := lineOf(out, line)
		if !strings.Contains(got, "--user auto") || !strings.Contains(got, "_kiln-"+name) {
			t.Errorf("box %s: doctor names %q, want its own user, _kiln-%s (--user auto)", name, got, name)
		}
	}
	// #237: on macOS only a box user lets kiln stop what an untrusted run
	// leaves outside its process group.
	if !strings.Contains(out, "outside its process group") {
		t.Errorf("doctor should say leftovers of untrusted runs are not stopped:\n%s", out)
	}
	for _, name := range []string{"own", "sysd"} {
		if !reportHas(out, "ok", "box "+name+":") {
			t.Errorf("doctor did not clear box %s:\n%s", name, out)
		}
	}
}

// A tool directory in a box user's PATH that another account can write lets
// that account, and any fork run as it, replace what the box user runs.
// While some boxes still run as the operator, /opt/homebrew/bin is exactly
// that (review of #229).
func TestDoctorWarnsAboutToolsAnotherAccountCanReplace(t *testing.T) {
	home := operatorHome(t)
	system := t.TempDir()
	shared := t.TempDir() // owned by the user running the test, not the box user
	writeUnit(t, filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"stillmine.plist"),
		`<plist><dict><key>WorkingDirectory</key><string>/srv/x</string></dict></plist>`)
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"own.plist"), daemonPlist("/Users/_kiln/boxes/own", "_kiln", shared+":/usr/bin"))

	var r doctorReport
	r.checkBoxUsers(boxHost{home: home, user: "op", goos: "darwin", systemDirs: []string{system}, usersDir: t.TempDir(),
		lookupUID: fakeUIDs(map[string]int{"_kiln": 401, "op": 501})})
	if out := r.String(); !reportHas(out, "warn", shared) {
		t.Errorf("doctor did not flag a PATH directory another account owns:\n%s", out)
	}
}

// Doctor run as the box user probes every other home, /Users/Shared
// included.
func TestDoctorAsTheBoxUserProbesTheOtherHomes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permission bits")
	}
	operatorHome(t)
	system := t.TempDir()
	users := t.TempDir()
	box := filepath.Join(users, "_kiln")
	if err := os.MkdirAll(box, 0o750); err != nil {
		t.Fatal(err)
	}
	plantSecrets(t, filepath.Join(users, "op"))
	plantSecrets(t, filepath.Join(users, "Shared"))
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"own.plist"), daemonPlist(filepath.Join(box, "boxes", "own"), "_kiln", "/usr/bin"))
	host := boxHost{home: box, user: "_kiln", goos: "darwin", systemDirs: []string{system}, usersDir: users,
		lookupUID: fakeUIDs(map[string]int{"_kiln": 401})}

	var r doctorReport
	r.checkBoxUsers(host)
	out := r.String()
	for _, who := range []string{"op", "Shared"} {
		if !reportHas(out, "warn", filepath.Join(users, who, ".kube")) {
			t.Errorf("doctor as the box user did not report %s's reachable credentials:\n%s", who, out)
		}
	}

	for _, who := range []string{"op", "Shared"} {
		dir := filepath.Join(users, who)
		if err := os.Chmod(dir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	r = doctorReport{}
	r.checkBoxUsers(host)
	if out := r.String(); strings.Contains(out, "can reach") || !reportHas(out, "ok", "no other home") {
		t.Errorf("doctor as the box user should clear closed homes:\n%s", out)
	}
}

// `kiln box list` finds boxes that run as their own user too, and says who.
func TestBoxListShowsWhoEachBoxRunsAs(t *testing.T) {
	repoWith(t, "")
	operatorHome(t)
	system := t.TempDir()
	prev := boxSystemUnitDirs
	boxSystemUnitDirs = []string{system}
	t.Cleanup(func() { boxSystemUnitDirs = prev })
	writeUnit(t, filepath.Join(system, boxLabelPrefix+"own.plist"), daemonPlist(t.TempDir(), "_kiln", "/usr/bin"))

	out, _, code := capture(t, "box", "list", "--json")
	if code != ExitOK || !strings.Contains(out, `"user": "_kiln"`) {
		t.Errorf("box list does not show the daemon box and its user (code %d):\n%s", code, out)
	}
}

// `kiln box uninstall` on a box that runs as its own user cannot boot out a
// system daemon without root: it prints the commands, and runs nothing.
func TestBoxUninstallOfADaemonBoxPrintsTheCommands(t *testing.T) {
	operatorHome(t)
	calls := recordingStubs(t)
	system := t.TempDir()
	prev := boxSystemUnitDirs
	boxSystemUnitDirs = []string{system}
	t.Cleanup(func() { boxSystemUnitDirs = prev })
	repo := t.TempDir()
	label := boxLabelPrefix + sanitise(filepath.Base(repo))
	unit := filepath.Join(system, label+".plist")
	writeUnit(t, unit, daemonPlist(repo, "_kiln", "/usr/bin"))

	out, _, code := capture(t, "box", "uninstall", "--dir", repo)
	if code != ExitOK {
		t.Fatalf("code %d:\n%s", code, out)
	}
	if raw, err := os.ReadFile(calls); err == nil {
		t.Fatalf("uninstall ran tools:\n%s", raw)
	}
	if _, err := os.Stat(unit); err != nil {
		t.Error("uninstall removed the daemon unit itself")
	}
	if !strings.Contains(out, "bootout system/"+label) && !strings.Contains(out, "disable --now "+label) {
		t.Errorf("uninstall does not print the commands:\n%s", out)
	}
}

// reportHas reports a report line at the given level containing want.
func reportHas(out, level, want string) bool {
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), level) && strings.Contains(line, want) {
			return true
		}
	}
	return false
}

// A box that opted into one kubeconfig (#181) names it as both KUBECONFIG and
// KILN_KUBECONFIG. Moved to its own user, the file is installed once and both
// keep naming the same copy: doctor's #181 check warns when they differ.
func TestBoxUserKeepsAKubeconfigOptInAsOneFile(t *testing.T) {
	home := operatorHome(t)
	env := baseEnv(home)
	signer := filepath.Join(home, "kiln", "signer.kubeconfig")
	env["KUBECONFIG"], env[execx.KubeconfigOptIn] = signer, signer
	shell := installedAgent(t, "darwin", home, filepath.Join(home, "app"), env, false, 5*time.Minute)
	p, err := newBoxUserPlan(shell, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err != nil {
		t.Fatal(err)
	}
	kc, opt := p.daemon.env["KUBECONFIG"], p.daemon.env[execx.KubeconfigOptIn]
	if kc != opt || withinDir(kc, home) || !withinDir(kc, p.boxHome) {
		t.Errorf("KUBECONFIG=%s KILN_KUBECONFIG=%s: want one copy in the box home", kc, opt)
	}
	n := 0
	for _, in := range p.installs {
		if in[0] == signer {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the kubeconfig is installed %d times: %v", n, p.installs)
	}
	if reach := kubeReach(p.daemon.env, home); reach != "" {
		t.Errorf("doctor's #181 check flags the moved box: %s", reach)
	}
}

// B1 (second review of #229): the program a unit names is taken from the
// operator-writable installed unit. On Linux `ExecStart=+/tmp/evil` would
// run as root on every tick (the + makes systemd ignore User=), and a
// relative path resolves against wherever the owner runs the script. Only a
// clean absolute path of plain characters is accepted, on both platforms.
func TestBoxUserRefusesAProgramThatIsNotAPlainAbsolutePath(t *testing.T) {
	home := operatorHome(t)
	for _, exe := range []string{"+/tmp/evil", "-/opt/homebrew/bin/kiln", "!/opt/kiln", "@/opt/kiln", ":/opt/kiln",
		"relative/kiln", "kiln", "/opt/../tmp/kiln", "/opt//kiln", "/opt/k\u202eiln", "/opt/x;id"} {
		for _, goos := range goosList {
			t.Run(goos+"/"+exe, func(t *testing.T) {
				a := installedAgent(t, goos, home, filepath.Join(home, "app"), baseEnv(home), false, 5*time.Minute)
				a.exe = exe
				switch goos {
				case "darwin":
					writeUnit(t, a.unit, a.plist())
				case "linux":
					// Written by hand: the operator-writable unit can say anything.
					svc := strings.Replace(a.service(), "ExecStart=/opt/homebrew/bin/kiln", "ExecStart="+exe, 1)
					writeUnit(t, a.servicePath(), svc)
				}
				if p, err := newBoxUserPlan(a, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home}); err == nil {
					t.Errorf("program %q accepted; unit:\n%s", exe, p.unit())
				}
			})
		}
	}
}

// B2: the operator's credential directories are what the box user must never
// get. A kubeconfig opt-in (or any credential setting) that names a file in
// one of them, directly or through a symlink, or a copy of ~/.kube/config,
// is refused, not installed with a note.
func TestBoxUserRefusesCredentialsFromTheOperatorsCredentialDirs(t *testing.T) {
	home := operatorHome(t)
	prod := filepath.Join(home, ".kube", "config")
	sshKey := filepath.Join(home, ".ssh", "id_ed25519")
	for _, f := range []string{prod, sshKey, filepath.Join(home, ".aws", "credentials")} {
		writeUnit(t, f, "SECRET "+f+"\n")
	}
	link := filepath.Join(home, "keys", "signer.kubeconfig")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, ".aws", "credentials"), link); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(home, "keys", "copy.yaml")
	raw, _ := os.ReadFile(prod)
	if err := os.WriteFile(copied, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]map[string]string{
		"kubeconfig opt-in":     {"KUBECONFIG": prod, execx.KubeconfigOptIn: prod},
		"cosign key in .ssh":    {"KILN_COSIGN_KEY": sshKey},
		"symlink into .aws":     {"KILN_COSIGN_KEY": link},
		"copy of kube config":   {execx.KubeconfigOptIn: copied, "KUBECONFIG": copied},
		"app key in .config/gh": {"KILN_GITHUB_APP_KEY_FILE": filepath.Join(home, ".config", "gh", "app.pem")},
	} {
		t.Run(name, func(t *testing.T) {
			e := baseEnv(home)
			for k, v := range env {
				e[k] = v
			}
			a := installedAgent(t, "darwin", home, filepath.Join(home, "app"), e, false, 5*time.Minute)
			if p, err := newBoxUserPlan(a, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home}); err == nil {
				t.Errorf("planned to install %v", p.installs)
			}
		})
	}

	// The script refuses too, at the moment it copies: the source's real
	// directory, and a byte-for-byte copy of ~/.kube/config.
	script := testPlan(t, "darwin", home).script()
	for _, w := range []string{`cd -P -- "$(/usr/bin/dirname -- "$1")" && pwd -P`, `/usr/bin/cmp -s -- "$1" "$OPERATOR_HOME/.kube/config"`} {
		if !strings.Contains(script, w) {
			t.Errorf("copy_credential lacks %q", w)
		}
	}
}

// Renamed units are parked outside the init system's directories, so neither
// launchd nor systemd can ever load a .migrated, .failed, .off or .removed one.
func TestBoxUserParksRenamedUnitsOutsideInitDirs(t *testing.T) {
	home := operatorHome(t)
	for _, goos := range goosList {
		script := testPlan(t, goos, home).script()
		for _, l := range strings.Split(script, "\n") {
			for _, suffix := range []string{".migrated", ".failed", ".off", ".removed"} {
				if !strings.Contains(l, suffix) {
					continue
				}
				for _, dir := range []string{"/LaunchAgents/", "/LaunchDaemons/", "systemd/user/", "/etc/systemd/system/"} {
					if strings.Contains(l, dir) {
						t.Errorf("%s: a renamed unit stays in %s: %s", goos, dir, l)
					}
				}
			}
		}
		for _, w := range []string{`MIGRATED="$AGENT_ASIDE/`, `"$DAEMON_ASIDE/`} {
			if !strings.Contains(script, w) {
				t.Errorf("%s script lacks %q", goos, w)
			}
		}
	}
}

// Linux: PATH in the system unit is escaped like every other value; a quote
// in it cannot end the assignment.
func TestBoxUserServicePathIsEscaped(t *testing.T) {
	home := operatorHome(t)
	t.Setenv("PATH", `/opt/a"b\c:/usr/bin`)
	a := installedAgent(t, "linux", home, filepath.Join(home, "app"), baseEnv(home), false, 5*time.Minute)
	if !strings.Contains(a.service(), `Environment="PATH=/opt/a\"b\\c:/usr/bin"`) {
		t.Errorf("plain install's PATH is not escaped:\n%s", a.service())
	}
	p, err := newBoxUserPlan(a, boxUserOptions{User: "_kiln", Operator: "op", OperatorUID: 501, OperatorHome: home})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.unit(), `Environment="PATH=/opt/a\"b\\c:/usr/bin"`) {
		t.Errorf("the box user's PATH is not escaped:\n%s", p.unit())
	}
}

// RLO and other format characters display one thing and mean another.
func TestPrintableRefusesFormatCharacters(t *testing.T) {
	for _, s := range []string{"a\u202eb", "a\u200bb", "a\u00a0b", "a\tb"} {
		if printable("x", s) == nil {
			t.Errorf("%q accepted", s)
		}
	}
	if err := printable("x", "/opt/homebrew/bin:/usr/bin k8s://ns/name 100%"); err != nil {
		t.Error(err)
	}
}

// The rest of the second review's should-fixes, as they appear in the script.
func TestBoxUserScriptSecondReviewChecks(t *testing.T) {
	home := operatorHome(t)
	for goos, wants := range map[string][]string{
		"darwin": {
			// Docker: the box user must be able to write the socket.
			`as_box /bin/test -w "$DOCKER_SOCKET" || die`,
			// Existing user: wheel as well as admin, and its own primary group.
			`/usr/sbin/dseditgroup -o checkmember -m "$BOX_USER" wheel`,
			`die "$BOX_USER exists with primary group`,
			// The home root chmods is the operator's, owned by the operator.
			`die "$OPERATOR_HOME is not the home of $OPERATOR`,
			`die "$OPERATOR_HOME is not owned by uid $OPERATOR_UID`,
			// An existing copy must be of this checkout.
			`[ "$(as_box /bin/cat "$DEST/.kiln/migrated-from")" = "$SRC" ] || die`,
			// No tick in flight when the old unit is booted out.
			`as_operator /usr/bin/lockf -k -t 1800 "$SRC/.kiln/lock" /bin/sh -c '/bin/launchctl bootout`,
			// The exact mode, special bits included.
			`HOME_MODE=$(/usr/bin/stat -f %Mp%Lp "$OPERATOR_HOME")`,
			// Every ancestor of the box home, up to /.
			`[ "$d" = / ] && break`,
		},
		"linux": {
			`as_box /usr/bin/test -w "$DOCKER_SOCKET" || die`,
			`[ "$uid" -gt 0 ] 2>/dev/null`,
			`sudo|wheel|admin|docker|lxd|disk`,
			`die "$OPERATOR_HOME is not the home of $OPERATOR`,
			`die "$OPERATOR_HOME is not owned by uid $OPERATOR_UID`,
			`[ "$(as_box /bin/cat "$DEST/.kiln/migrated-from")" = "$SRC" ] || die`,
			`--user stop "$LABEL.timer"`,
			`as_operator /usr/bin/flock -w 1800 "$SRC/.kiln/lock" /bin/true`,
			`[ "$d" = / ] && break`,
		},
	} {
		script := testPlan(t, goos, home).script()
		for _, w := range wants {
			if !strings.Contains(script, w) {
				t.Errorf("%s script lacks %q", goos, w)
			}
		}
		// The operator's home is checked before root changes its mode, and
		// no tick is in flight before the old unit goes.
		if i, j := strings.Index(script, `is not the home of $OPERATOR`), strings.Index(script, `/bin/chmod 700 "$OPERATOR_HOME"`); i < 0 || j < 0 || i > j {
			t.Errorf("%s: the operator's home is not checked before it is closed", goos)
		}
		wait, stop := `/usr/bin/lockf -k -t 1800`, `/bin/launchctl bootstrap system`
		if goos == "linux" {
			wait, stop = `/usr/bin/flock -w 1800`, `--user disable --now "$LABEL.timer"`
		}
		if i, j := strings.Index(script, wait), strings.Index(script, stop); i < 0 || j < 0 || i > j {
			t.Errorf("%s: the old unit is stopped without waiting for its tick", goos)
		}
	}
}

// The instructions have the owner copy the script somewhere only root can
// write before reviewing it, and run that copy: the file kiln wrote is the
// operator's, and anything running as the operator could change it between
// review and run.
func TestBoxUserInstructionsRunARootOwnedCopy(t *testing.T) {
	home := operatorHome(t)
	recordingStubs(t)
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	installedAgent(t, goosOfHost(t), home, repo.Dir, baseEnv(home), false, 5*time.Minute)
	script := filepath.Join(t.TempDir(), "migrate.sh")
	out, _, code := capture(t, "box", "install", "--user", "_kiln", "--dir", repo.Dir, "--script", script)
	if code != ExitOK {
		t.Fatalf("code %d:\n%s", code, out)
	}
	rootDir := "/var/root/"
	if goosOfHost(t) == "linux" {
		rootDir = "/root/"
	}
	for _, w := range []string{"sudo /usr/bin/install -m 600 -o root", rootDir, "sudo /bin/sh " + rootDir} {
		if !strings.Contains(out, w) {
			t.Errorf("instructions lack %q:\n%s", w, out)
		}
	}
}
