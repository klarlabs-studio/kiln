package cli

import (
	"context"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/binpath"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitguard"
	"go.klarlabs.de/kiln/internal/infrastructure/toolguard"
)

// runBox installs, inspects and removes the schedule that ticks a repository.
//
// The reason this is a command and not a paragraph in the documentation: the
// step between "kiln works here" and "kiln is my CI" was previously a cron
// line with a token in it, or a Kubernetes manifest and a toolchain image to
// maintain. Both are places people stop. A box is just a machine that already
// has your tools on it — usually the one you are typing on — and the schedule
// is four lines of plist that nobody should have to write.
func runBox(ctx context.Context, args []string, io IO) error {
	fs := newFlagSet("box", io)
	every := fs.Duration("every", 5*time.Minute, "how often to tick")
	dir := fs.String("dir", "", "repository to watch (default: the working directory)")
	branchesOnly := fs.Bool("branches-only", false,
		"watch the tracked branch only, ignoring pull requests and tags")
	// The action is pulled out before parsing, so `box install --every 10m`
	// works. Go's flag package stops at the first non-flag argument, which
	// meant every flag written after the verb — the natural way to write it —
	// was silently ignored, defaults applied, and nothing said so.
	keepSSH := fs.Bool("keep-ssh", false,
		"install: leave a github.com SSH remote on SSH (its key must need no passphrase or agent)")
	asJSON := fs.Bool("json", false, "list, tools-report: emit JSON")
	box := fs.String("box", "", "log, ack-tools, tools-report: the box, by name, or auto for the box watching --dir")
	all := fs.Bool("all", false, "ack-tools, tools-report: every box's records")
	acknowledged := fs.Bool("acknowledged", false, "tools-report: the records acknowledgements replaced, as kept (#314)")
	lines := fs.Int("lines", 200, "log: how many of the last lines to print")
	runAs := fs.String("user", "",
		"install: run the box as this dedicated user (ADR 0015), or auto for the box's own, "+
			"_kiln-<box> (ADR 0017); writes the privileged steps as a script to review and run with "+
			"sudo, and changes nothing itself")
	boxHome := fs.String("box-home", "", "install --user: the box user's home (default /Users/<user>, /var/lib/<user> on Linux)")
	scriptPath := fs.String("script", "", "install --user: write the script here instead of printing it")
	shareUser := fs.Bool("share-user", false,
		"install --user: run the box as a user other boxes run as too, on purpose (ADR 0017 amendment 1); "+
			"their units must say so too")
	dockerHost := fs.String("docker-host", "",
		"install --user, repin: the engine the box user starts, a unix socket in its home "+
			"(unix:///Users/<box user>/.colima/default/docker.sock), "+"or the default socket; repin: or none")
	leftEngineGone := fs.Bool("left-engine-gone", false,
		"install: the engine the box's unit names now is gone for good (Docker Desktop removed, the VM "+
			"deleted), so kiln does not check what still runs there; refused while it answers")
	withoutDocker := fs.Bool("without-docker", false,
		"install --user: the box needs no Docker engine; the script warns instead of refusing without one")
	kubeconfig := fs.String("kubeconfig", "",
		"install: the one kubeconfig the box's trusted runs may use, a least-privilege file for a "+
			"k8s:// signer or a test cluster (default: none; runs get KUBECONFIG="+os.DevNull+")")
	var trust teamList
	fs.Var(&trust, "trust-vendor-team",
		"install: a Developer ID team ID whose notarized self-updates the tool guard accepts on macOS (repeatable)")
	action, rest := splitAction(args)
	if err := fs.Parse(rest); err != nil {
		return wrapExit(ExitUsage, err)
	}
	if len(trust) > 0 && action != "install" {
		return failWith(ExitUsage, "--trust-vendor-team is for kiln box install")
	}
	repo, err := boxDir(*dir)
	if err != nil {
		return wrapExit(ExitConfig, err)
	}

	if *runAs != "" && action != "install" {
		return failWith(ExitUsage, "--user is for `kiln box install` only")
	}
	if *shareUser && (action != "install" || *runAs == "") {
		return failWith(ExitUsage, "--share-user is for `kiln box install --user`")
	}
	if *dockerHost != "" && action != "repin" && (action != "install" || *runAs == "") {
		return failWith(ExitUsage, "--docker-host is for `kiln box install --user` and `kiln box repin`")
	}

	switch action {
	case "list":
		return listBoxes(io, *asJSON)
	case "log":
		if *box != "" {
			b, err := selectBox(ctx, *box, repo)
			if err != nil {
				return err
			}
			repo = b.Dir
		}
		return tailBoxLog(io, repo, *lines)
	case "ack-tools":
		return ackTools(ctx, io, repo, *box, *all)
	case "tools-report":
		return toolsReport(ctx, io, repo, *box, *all, *asJSON, *acknowledged)
	}

	agent, err := newAgent(repo, *every, *branchesOnly)
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	agent.keepSSH = *keepSSH
	agent.leftEngineGone = *leftEngineGone
	if err := agent.useKubeconfig(*kubeconfig); err != nil {
		return wrapExit(ExitConfig, err)
	}
	if err := agent.trustVendorTeams(trust); err != nil {
		return wrapExit(ExitConfig, err)
	}

	switch action {
	case "install":
		if *runAs != "" {
			o, err := currentOperator()
			if err != nil {
				return wrapExit(ExitConfig, err)
			}
			o.User, o.BoxHome, o.WithoutDocker, o.DockerHost = *runAs, *boxHome, *withoutDocker, *dockerHost
			o.ShareUser = *shareUser
			o.LeftEngineGone = *leftEngineGone
			// The installed box's own settings are moved as they are; only
			// what was named on this command line replaces them.
			fs.Visit(func(f *flag.Flag) {
				switch f.Name {
				case "every":
					o.Every, o.EverySet = *every, true
				case "branches-only":
					o.BranchesOnly, o.BranchesOnlySet = *branchesOnly, true
				}
			})
			return agent.installAsUser(ctx, io, o, *scriptPath)
		}
		// A box that runs from a system unit, as its own user, is not
		// installed again as you: an agent beside it would run the same box
		// twice, once with your HOME, and its unit (its engine, its mark of a
		// shared user) is root's to change, never by this.
		if unit := daemonUnitFor(agent.label); unit != "" {
			return failWith(ExitConfig, "%s runs as its own user from the system unit %s: kiln box install "+
				"would add a second schedule for it as you. Change its engine with kiln box repin; remove it "+
				"with kiln box uninstall", agent.label, unit)
		}
		// A reinstall starts from the unit it replaces (#381): the shell or
		// a flag replaces a value only where it sets one, and says so.
		if err := agent.startFromInstalled(io, fs); err != nil {
			return err
		}
		// The engine is pinned for the box here, once (#262).
		if err := agent.pinDocker(ctx); err != nil {
			return wrapExit(ExitConfig, err)
		}
		agent.printNotes(io)
		return agent.install(ctx, io)
	case "status":
		return agent.status(io)
	case "uninstall":
		return agent.uninstall(ctx, io)
	case "repin":
		return agent.repin(io, *dockerHost)
	default:
		return failWith(ExitUsage, "usage: kiln box install|status|uninstall [--every 5m] [--keep-ssh] [--kubeconfig file] [--trust-vendor-team TEAMID] [--user name [--script file] [--docker-host unix:///…]] | repin --docker-host unix:///…|none | list [--json] | log [--box name|auto] [--lines N] | ack-tools [--box name|auto | --all] | tools-report [--box name|auto | --all] [--acknowledged] [--json]")
	}
}

// boxActions are the verbs of `kiln box`, for the MCP parity test.
var boxActions = []string{"install", "status", "uninstall", "list", "log", "ack-tools", "tools-report"}

// splitAction separates the verb from the flags, wherever the verb appears.
func splitAction(args []string) (string, []string) {
	for i, a := range args {
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a, append(append([]string{}, args[:i]...), args[i+1:]...)
	}
	return "", args
}

func boxDir(dir string) (string, error) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd
	}
	return filepath.Abs(dir)
}

// agent is one scheduled tick, described in whatever the platform's init
// system wants.
type agent struct {
	// leftEngineGone: the engine the installed unit names is gone for good
	// (--left-engine-gone), so it is not checked; refused while it answers.
	leftEngineGone bool
	repo           string
	every          time.Duration
	exe            string
	label          string
	unit           string
	goos           string
	// branchesOnly runs `poll` rather than `watch`: the tracked branch, no
	// pull requests, no tags, and no GitHub token needed for any of it.
	branchesOnly bool
	// env is kiln's operator configuration, captured from the installing
	// shell. See carried.
	env map[string]string
	// keepSSH leaves a github.com SSH remote as it is (#193).
	keepSSH bool
	// guard is the git guard whose baseline kiln's own write to the
	// clone's config moves; nil is the box's default.
	guard *gitguard.Guard
	// unitPath is the PATH of the unit a reinstall replaces, kept over the
	// installing shell's (#381).
	unitPath string
	// keptEngine is the docker engine the replaced unit pinned; it stays
	// unless the installing shell sets DOCKER_HOST (#381).
	keptEngine string
	// notes are what a reinstall kept, replaced or did not carry over,
	// printed by name.
	notes []string
}

// command is what the schedule runs.
//
// A first box usually wants the branch only. Pointing a fresh box at a
// repository with a dozen open pull requests means gating all of them before
// it gets to the branch you actually care about, and on a laptop that is an
// afternoon of fans.
func (a *agent) command() string {
	if a.branchesOnly {
		return "poll"
	}
	return "watch"
}

func newAgent(repo string, every time.Duration, branchesOnly bool) (*agent, error) {
	if every < time.Minute {
		// Below a minute the ticks overlap their own fetch and the repository
		// lock spends the day refusing them.
		return nil, fmt.Errorf("--every %s is too frequent; a minute is the floor", every)
	}

	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("cannot find the kiln binary: %w", err)
	}
	exe = scheduledPath(exe)

	a := &agent{
		repo: repo, every: every, exe: exe, goos: runtime.GOOS, branchesOnly: branchesOnly,
		env: carriedEnv(),
	}
	// The tick tells the build queue when it is back, so a box that just
	// built waits for this one's deferred job until then (#217).
	a.env["KILN_TICK_EVERY"] = every.String()
	// A value with a newline would end a plist string or add a systemd
	// directive: refused, never written (review of #229).
	if err := printable("directory", repo); err != nil {
		return nil, err
	}
	if err := printable("PATH", a.path()); err != nil {
		return nil, err
	}
	for k, v := range a.env {
		if err := printable(k, v); err != nil {
			return nil, err
		}
	}
	// The box would refuse to boot on it, or keep its records in its clone.
	if err := envconfig.ValidateGitGuardDir(a.env["KILN_GITGUARD_DIR"]); err != nil {
		return nil, err
	}
	a.pinKubeconfig()
	a.label = "de.klarlabs.kiln." + sanitise(filepath.Base(repo))

	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	switch a.goos {
	case "darwin":
		a.unit = filepath.Join(home, "Library", "LaunchAgents", a.label+".plist")
	case "linux":
		a.unit = filepath.Join(home, ".config", "systemd", "user", a.label+".timer")
	default:
		return nil, fmt.Errorf("kiln box supports macOS and Linux; on %s, run `kiln watch --every %s` "+
			"under whatever supervises processes there", a.goos, every)
	}
	return a, nil
}

func (a *agent) install(ctx context.Context, io IO) error {
	if err := os.MkdirAll(filepath.Dir(a.unit), 0o750); err != nil {
		return wrapExit(ExitError, err)
	}
	if err := a.setUpPush(ctx, io); err != nil {
		return wrapExit(ExitConfig, err)
	}
	a.recordRemoteURL(ctx, io)

	// Read before the unit is rewritten: reinstalling a signer box without
	// --kubeconfig drops its opt-in, and it should not do that silently.
	dropped := a.previousOptIn()

	var body string
	switch a.goos {
	case "darwin":
		body = a.plist()
	case "linux":
		if err := os.WriteFile(a.servicePath(), []byte(a.service()), 0o600); err != nil {
			return wrapExit(ExitError, err)
		}
		body = a.timer()
	}
	if err := os.WriteFile(a.unit, []byte(body), 0o600); err != nil {
		return wrapExit(ExitError, err)
	}

	if err := a.load(ctx); err != nil {
		return wrapExit(ExitError, err)
	}

	scope := "every ref"
	if a.branchesOnly {
		scope = "the tracked branch only"
	}
	io.print(fmt.Sprintf("watching %s (%s) every %s\n", a.repo, scope, a.every))
	io.print("  unit  " + a.unit + "\n")
	io.print("  logs  " + a.logPath() + "\n")
	if len(a.env) > 0 {
		io.print("  env   " + strings.Join(slices.Sorted(maps.Keys(a.env)), ", ") + "\n")
	}
	if opt := a.env[execx.KubeconfigOptIn]; opt != "" {
		io.print("  kube  " + opt + " (opted in; its runs use this kubeconfig and no other)\n")
	} else {
		io.print("  kube  none: runs get KUBECONFIG=" + os.DevNull + ", never ~/.kube/config\n")
	}
	if dropped != "" {
		io.printf("\nThe unit this replaced opted into the kubeconfig %s; this install did not, so the\n"+
			"box's runs now get KUBECONFIG=%s and a k8s:// signer reaches no cluster. To keep it:\n"+
			"  kiln box install --kubeconfig %s\n", dropped, os.DevNull, dropped)
	}
	if names := withheldIdentity(); len(names) > 0 {
		io.print("\n" + strings.Join(names, ", ") + " held an age identity and was not written into the unit:\n" +
			"the unit is a plain-text file. Store the identity with `kiln signing identity` and set\n" +
			"KILN_SIGNING_IDENTITY=keychain:<box>.\n")
	}
	if withheldPassword() {
		io.print("\nCOSIGN_PASSWORD is set but was not written into the unit: it is a secret and the\n" +
			"unit is a plain-text file. The box will wait on cosign's prompt. Use a KMS or k8s://\n" +
			"key, or an unencrypted key file with COSIGN_PASSWORD set and empty.\n")
	}
	io.print("\n")
	io.print("It ticks as you, with your toolchain, and reads the token from `kiln login`\n" +
		"or the GitHub App; its git pushes with that token, not your SSH agent.\n")
	io.print("Stop it with: kiln box uninstall\n")
	return nil
}

func (a *agent) status(io IO) error {
	if _, err := os.Stat(a.unit); err != nil {
		io.print("no schedule installed for " + a.repo + "\n\nRun: kiln box install\n")
		return nil
	}
	io.print("installed: " + a.unit + "\n")
	// Every box's records hold this box's trusted runs to them.
	printVendorUpdates(io, toolguard.New(envconfig.Load().ToolGuardDir, nil), "")

	// A schedule whose binary has been deleted keeps its unit file, stays
	// listed by launchctl, and simply never runs again — no log line, no
	// status, nothing to alert on. Upgrading kiln used to do exactly that, so
	// "installed" on its own is not a useful thing to say.
	//
	// Read from the installed unit, not from a.exe. a.exe is the kiln running
	// right now, which after an upgrade is a perfectly good binary that the
	// schedule knows nothing about — checking it reports health while the box
	// is dead, which is the mistake this check exists to catch.
	if scheduled := a.scheduledBinary(); scheduled != "" {
		if _, err := os.Stat(scheduled); err != nil {
			io.printf("PROBLEM: the scheduled binary no longer exists: %s\n"+
				"  the schedule is loaded and will never run. This is what an\n"+
				"  upgrade does to a box installed by an older build.\n\n"+
				"Run: kiln box install --dir %s\n", scheduled, a.repo)
			return nil
		}
	}

	info, err := os.Stat(a.logPath())
	if err != nil {
		io.print("no log yet — the first tick has not run\n")
		return nil
	}
	io.print(fmt.Sprintf("last tick wrote %s at %s\n",
		a.logPath(), info.ModTime().Format(time.RFC3339)))
	return nil
}

func (a *agent) uninstall(ctx context.Context, io IO) error {
	if unit := daemonUnitFor(a.label); unit != "" {
		a.uninstallDaemon(io, unit)
		return nil
	}
	_ = a.unload(ctx)
	removed := false
	for _, path := range []string{a.unit, a.servicePath()} {
		if path == "" {
			continue
		}
		if err := os.Remove(path); err == nil {
			removed = true
		}
	}
	if !removed {
		io.print("nothing installed for " + a.repo + "\n")
		return nil
	}
	io.print("schedule removed. The ledger and retained output under .kiln/ are untouched.\n")
	return nil
}

func (a *agent) load(ctx context.Context) error {
	run := execx.NewSystem()
	switch a.goos {
	case "darwin":
		// bootout first, so `install` twice is a reload rather than an error
		// about the label already being loaded.
		_, _ = run.Run(ctx, execx.Cmd{Name: "launchctl", Args: []string{"bootout", a.domain() + "/" + a.label}})
		_, err := run.Run(ctx, execx.Cmd{Name: "launchctl", Args: []string{"bootstrap", a.domain(), a.unit}})
		return err
	case "linux":
		if _, err := run.Run(ctx, execx.Cmd{Name: "systemctl", Args: []string{"--user", "daemon-reload"}}); err != nil {
			return err
		}
		_, err := run.Run(ctx, execx.Cmd{
			Name: "systemctl", Args: []string{"--user", "enable", "--now", filepath.Base(a.unit)},
		})
		return err
	}
	return nil
}

func (a *agent) unload(ctx context.Context) error {
	run := execx.NewSystem()
	switch a.goos {
	case "darwin":
		_, err := run.Run(ctx, execx.Cmd{Name: "launchctl", Args: []string{"bootout", a.domain() + "/" + a.label}})
		return err
	case "linux":
		_, err := run.Run(ctx, execx.Cmd{
			Name: "systemctl", Args: []string{"--user", "disable", "--now", filepath.Base(a.unit)},
		})
		return err
	}
	return nil
}

func (a *agent) domain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func (a *agent) logPath() string { return boxLogPath(a.repo) }

// boxLogPath is where a box's unit sends its output. One function rather
// than two literals, because the watcher rotates this file: if the unit and
// the rotation ever disagreed, the log would grow forever again while a file
// nobody writes was dutifully trimmed.
func boxLogPath(repo string) string {
	return filepath.Join(repo, ".kiln", "box.log")
}

func (a *agent) servicePath() string {
	if a.goos != "linux" {
		return ""
	}
	return strings.TrimSuffix(a.unit, ".timer") + ".service"
}

// path is the PATH the schedule runs with, captured at install time.
//
// Not decoration. A launchd agent inherits a minimal PATH —
// /usr/bin:/bin:/usr/sbin:/sbin — and everything kiln shells out to lives
// somewhere else: warden, golangci-lint, cosign, and Go itself are all in
// /opt/homebrew/bin or ~/go/bin. The first box installed without this
// discovered thirteen commits and failed all thirteen with "warden is the
// source gate and kiln cannot pass a commit without it".
//
// Baking in the installing shell's PATH is a real trade: a tool installed
// somewhere new later will not be found until `kiln box install` is run again.
// That is a comprehensible failure with an obvious fix, which the silent
// minimal-PATH version is not.
func (a *agent) path() string {
	if a.unitPath != "" {
		return a.unitPath
	}
	path := os.Getenv("PATH")
	if path == "" {
		return "/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	}
	return path
}

// plist is the launchd job.
//
// RunAtLoad so `install` proves itself immediately rather than leaving the
// operator to wonder for five minutes. No token in here: kiln reads the
// keychain, which is the entire reason `kiln login` exists.
func (a *agent) plist() string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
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
  <key>ProcessType</key><string>Standard</string>
</dict>
</plist>
`, a.label, xmlText(a.exe), a.command(), a.repo, xmlText(a.path()), a.plistEnv(),
		int(a.every.Seconds()), a.logPath(), a.logPath())
}

func (a *agent) service() string {
	return fmt.Sprintf(`[Unit]
Description=kiln tick for %s

[Service]
Type=oneshot
WorkingDirectory=%s
%s
%sExecStart=%s %s --once
StandardOutput=append:%s
StandardError=append:%s
`, a.repo, systemdEscape(a.repo), systemdEnvironment("PATH", a.path()), a.serviceEnv(), systemdEscape(a.exe), a.command(), a.logPath(), a.logPath())
}

func (a *agent) timer() string {
	return fmt.Sprintf(`[Unit]
Description=kiln tick for %s

[Timer]
OnBootSec=1min
OnUnitActiveSec=%ds
Persistent=true

[Install]
WantedBy=timers.target
`, a.repo, int(a.every.Seconds()))
}

// sanitise makes a label out of a directory name.
func sanitise(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "repo"
	}
	return out
}

// scheduledPath is the binary a schedule should name.
//
// Not the resolved one: under Homebrew that is Caskroom/kiln/<version>/kiln,
// and `brew upgrade` deletes the directory. The job stays loaded, launchctl
// still lists it, and nothing runs again. A box that stops silently is worse
// than no box, because the operator believes commits are being gated.
//
// The same question the keychain access list asks, so the same answer:
// binpath.Stable is shared by both, rather than written twice and drifting.
func scheduledPath(exe string) string { return binpath.Stable(exe) }

// scheduledBinary is the program the installed unit actually names, or empty
// when it cannot be read.
//
// Deliberately a substring scan rather than a plist or ini parser: the check
// is a courtesy, and a unit this cannot read should produce no output rather
// than an error about XML. Both formats put the program first, which is the
// only field wanted.
func (a *agent) scheduledBinary() string {
	raw, err := os.ReadFile(a.unit)
	if err != nil {
		return ""
	}
	text := string(raw)

	if a.goos == "darwin" {
		// Anchored on the key, not on the first <string> in the file: a real
		// plist opens with <key>Label</key><string>de.klarlabs.kiln.x</string>,
		// so scanning from the top returns the label. It is not a file, so the
		// check still fired — for the wrong reason and naming the wrong thing.
		i := strings.Index(text, "<key>ProgramArguments</key>")
		if i < 0 {
			return ""
		}
		const open, close = "<string>", "</string>"
		j := strings.Index(text[i:], open)
		if j < 0 {
			return ""
		}
		rest := text[i+j+len(open):]
		k := strings.Index(rest, close)
		if k < 0 {
			return ""
		}
		return rest[:k]
	}

	// systemd: ExecStart=/path/to/kiln watch ...
	for line := range strings.SplitSeq(text, "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart="); ok {
			return strings.Fields(after)[0]
		}
	}
	return ""
}
