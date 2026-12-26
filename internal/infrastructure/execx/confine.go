package execx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Confinement asks the kernel to keep a repository-authored command off the
// operator's disk (#66 split 7, threat model B2-I2).
//
// The command may write its worktree (Root), the paths in Writable and a
// scratch directory kiln creates for it as HOME and TMPDIR. It may read the
// system's toolchain directories, the directories on PATH and the box clone's
// git directory. Everything else, the operator's home above all, is closed:
// ~/.aws, ~/.docker/config.json, an App key file, a cosign key, kiln's token
// file and the trusted Go build cache.
//
// What it does not cover, said here so nobody reads it as a sandbox:
// the network stays open, connect(2) to a socket that already exists (the
// docker socket among them, B2-E2) is not a filesystem access Landlock
// governs, and CPU, memory and process counts are not limited (B2-D1).
//
// Landlock is a Linux LSM. Elsewhere, and on a Linux kernel without it, the
// request is honoured as KILN_CONFINE says: auto (the default) runs the
// command unconfined, required refuses to run it, off never confines.
type Confinement struct {
	// Root is the worktree. Required.
	Root string
	// Writable are further directories the command may write, such as the
	// untrusted Go build cache. Each is created if it does not exist.
	Writable []string
	// Readable are further directories the command may read and never
	// write, such as the clone's object store a private tree reads through
	// its alternates (#345).
	Readable []string
	// GitCommon and GitPrivate are the git directories of a worktree
	// registered in the clone: the clone's, which the command reads, and
	// the worktree's own corner of it, which it writes. The caller learns
	// both when it checks the tree out, before anything runs there; they
	// are never read from Root, which the command writes. Empty for a tree
	// with a repository of its own.
	GitCommon  string
	GitPrivate string
}

const (
	// ConfinedEnv is set in the environment of a command that runs under
	// Landlock. Its absence means no kernel restriction was applied.
	ConfinedEnv = "KILN_CONFINED"
	// ConfinedLandlock is ConfinedEnv's value.
	ConfinedLandlock = "landlock"

	// confineModeEnv is the operator's switch: auto, required or off.
	confineModeEnv = "KILN_CONFINE"
	// confineReadEnv lists extra read-only paths, separated like PATH, for
	// a toolchain that lives outside the system directories.
	confineReadEnv = "KILN_CONFINE_READ"
	// confinePlanEnv carries the plan from kiln to its own re-executed
	// binary, which applies it and execs the command. Never reaches the
	// command itself.
	confinePlanEnv = "KILN_INTERNAL_CONFINE_PLAN"
)

// ErrConfineUnavailable is returned when KILN_CONFINE=required and the
// kernel cannot confine.
var ErrConfineUnavailable = errors.New("KILN_CONFINE=required, but Landlock is not available on this kernel")

// ConfineMode is the operator's choice of how to treat a confinement request.
type ConfineMode string

const (
	ConfineAuto     ConfineMode = "auto"
	ConfineRequired ConfineMode = "required"
	ConfineOff      ConfineMode = "off"
)

// ParseConfineMode reads KILN_CONFINE. Empty is auto; anything unknown is an
// error rather than a guess, because guessing "off" would be the unsafe one.
func ParseConfineMode(v string) (ConfineMode, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "auto":
		return ConfineAuto, nil
	case "required", "require", "on", "1", "true":
		return ConfineRequired, nil
	case "off", "0", "false", "no":
		return ConfineOff, nil
	default:
		return "", fmt.Errorf("%s=%q: want auto, required or off", confineModeEnv, v)
	}
}

// ConfineStatus says, for kiln doctor and the logs, what an untrusted run
// gets on this machine.
func ConfineStatus() string {
	mode, err := ParseConfineMode(os.Getenv(confineModeEnv))
	if err != nil {
		return err.Error()
	}
	return ConfineStatusOf(mode)
}

// ConfineStatusOf is ConfineStatus for a mode read elsewhere: doctor reads
// the box's unit (#383).
func ConfineStatusOf(mode ConfineMode) string {
	switch {
	case mode == ConfineOff:
		return "off (KILN_CONFINE=off): untrusted runs can read the box user's files"
	case LandlockAvailable():
		return fmt.Sprintf("landlock (ABI %d): untrusted runs are confined to their worktree", LandlockABI())
	case mode == ConfineRequired:
		return "unavailable, and KILN_CONFINE=required: untrusted runs will refuse to start"
	default:
		return "unavailable on this kernel: untrusted runs can read the box user's files"
	}
}

// confinePlan is what the trampoline applies: absolute directories only.
type confinePlan struct {
	Cmd  string   `json:"cmd"`
	Args []string `json:"args"`
	RW   []string `json:"rw"`
	RO   []string `json:"ro"`
}

// systemReadOnly are the directories a toolchain needs to read. Nothing here
// is the box user's: /etc holds system configuration, and a box that keeps
// its own credentials under /etc readable by its user should not.
// /run/systemd/resolve and not /run: /run/user/<uid> holds the user's
// keyrings and container registry logins.
var systemReadOnly = []string{
	"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32",
	"/etc", "/opt", "/nix/store", "/proc", "/sys", "/run/systemd/resolve",
}

// plan works out what a confined command may touch. home is the box user's
// home directory: no grant may contain it, so a PATH entry of $HOME or /
// cannot open the whole disk again.
func (c Confinement) plan(cmdPath string, args, env []string, scratch, home string) (confinePlan, error) {
	if !filepath.IsAbs(c.Root) {
		return confinePlan{}, fmt.Errorf("execx: confine root %q is not absolute", c.Root)
	}
	p := confinePlan{Cmd: cmdPath, Args: args}
	p.RW = append(p.RW, c.Root, scratch)
	for _, w := range c.Writable {
		if !filepath.IsAbs(w) {
			return confinePlan{}, fmt.Errorf("execx: confine writable %q is not absolute", w)
		}
		if contains(w, home) {
			return confinePlan{}, fmt.Errorf("execx: confine writable %q contains the home directory", w)
		}
		p.RW = append(p.RW, w)
	}

	// Read: git, go's VCS stamping and warden all read the repository.
	// Write only the worktree's own corner of it (its index and HEAD),
	// never the shared config, hooks, refs or objects a trusted run reads
	// next (#141).
	if c.GitCommon != "" {
		if !filepath.IsAbs(c.GitCommon) || contains(c.GitCommon, home) {
			return confinePlan{}, fmt.Errorf("execx: confine git directory %q must be absolute and must not contain the home directory", c.GitCommon)
		}
		p.RO = append(p.RO, filepath.Clean(c.GitCommon))
	}
	if c.GitPrivate != "" {
		if !filepath.IsAbs(c.GitPrivate) || contains(c.GitPrivate, home) {
			return confinePlan{}, fmt.Errorf("execx: confine git directory %q must be absolute and must not contain the home directory", c.GitPrivate)
		}
		p.RW = append(p.RW, filepath.Clean(c.GitPrivate))
	}

	for _, dir := range c.Readable {
		if !filepath.IsAbs(dir) || contains(dir, home) {
			return confinePlan{}, fmt.Errorf("execx: confine readable %q must be absolute and must not contain the home directory", dir)
		}
		p.RO = append(p.RO, filepath.Clean(dir))
	}
	p.RO = append(p.RO, systemReadOnly...)
	p.RO = append(p.RO, filepath.Dir(cmdPath))
	if real, err := filepath.EvalSymlinks(cmdPath); err == nil {
		p.RO = append(p.RO, filepath.Dir(real))
	}
	if root := goroot(env); root != "" {
		p.RO = append(p.RO, root)
	}
	for _, dir := range filepath.SplitList(lookupEnv(env, "PATH")) {
		if filepath.IsAbs(dir) && !contains(dir, home) {
			p.RO = append(p.RO, filepath.Clean(dir))
		}
	}
	for _, dir := range filepath.SplitList(os.Getenv(confineReadEnv)) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) || contains(dir, home) {
			return confinePlan{}, fmt.Errorf("execx: %s entry %q must be absolute and must not contain the home directory", confineReadEnv, dir)
		}
		p.RO = append(p.RO, filepath.Clean(dir))
	}
	return p, nil
}

// contains reports whether dir is inner or one of its ancestors. An empty
// inner (no known home) is contained by nothing.
func contains(dir, inner string) bool {
	if inner == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(inner))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// goroot finds the Go installation the command will use: GOROOT if set,
// otherwise the root of the `go` on PATH, recognised by its src/runtime.
func goroot(env []string) string {
	if v := lookupEnv(env, "GOROOT"); filepath.IsAbs(v) {
		return v
	}
	for _, dir := range filepath.SplitList(lookupEnv(env, "PATH")) {
		bin, err := filepath.EvalSymlinks(filepath.Join(dir, "go"))
		if err != nil {
			continue
		}
		root := filepath.Dir(filepath.Dir(bin))
		if info, err := os.Stat(filepath.Join(root, "src", "runtime")); err == nil && info.IsDir() {
			return root
		}
	}
	return ""
}

func lookupEnv(env []string, name string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], name+"="); ok {
			return v
		}
	}
	return ""
}

// confinedEnv points everything that would write under the operator's home
// at the scratch directory. Replaced, not appended: Linux getenv returns the
// first match, so a second HOME would leave the operator's in force.
func confinedEnv(env []string, scratch string, writable []string) []string {
	drop := map[string]bool{
		"GOPATH": true, "GOMODCACHE": true, "GOENV": true, "CARGO_HOME": true,
		confinePlanEnv: true, ConfinedEnv: true,
	}
	// A GOCACHE kiln granted stays. One it did not would make every go
	// command fail on an unwritable cache, so it falls back to the scratch.
	if gc := lookupEnv(env, "GOCACHE"); gc != "" && !granted(gc, writable) {
		drop["GOCACHE"] = true
	}
	set := []string{
		"HOME=" + scratch,
		"TMPDIR=" + scratch,
		"TMP=" + scratch,
		"TEMP=" + scratch,
		"XDG_CACHE_HOME=" + filepath.Join(scratch, ".cache"),
		"XDG_CONFIG_HOME=" + filepath.Join(scratch, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(scratch, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(scratch, ".local", "state"),
	}
	// A coverage-instrumented kiln (go test -cover) writes counters when the
	// trampoline starts; they must land somewhere it may write.
	if lookupEnv(env, "GOCOVERDIR") != "" {
		set = append(set, "GOCOVERDIR="+scratch)
	}
	for _, kv := range set {
		name, _, _ := strings.Cut(kv, "=")
		drop[name] = true
	}
	out := make([]string, 0, len(env)+len(set))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		// npm reads its settings in any case: NPM_CONFIG_CACHE is the cache.
		if !drop[name] && !strings.EqualFold(name, "npm_config_cache") {
			out = append(out, kv)
		}
	}
	return append(out, set...)
}

// scratchHome is what a run without secrets gets where the kernel cannot
// confine it (macOS, #339): the scratch HOME and caches confinedEnv gives a
// confined one, and nothing else. It is hygiene, not a boundary: the command
// keeps the box user's uid and can still write the box's caches by absolute
// path, so KILN_CONFINED stays unset. A run that publishes never reads those
// caches (freshcache), which is what keeps such writes out of a release.
//
// The box's toolchains stay where they are: rustup's proxies find theirs
// under RUSTUP_HOME, whose default is the HOME this replaces.
func scratchHome(c Cmd, env []string) (Cmd, func(), error) {
	noop := func() {}
	for _, w := range c.Confine.Writable {
		if err := os.MkdirAll(w, 0o700); err != nil {
			return c, noop, fmt.Errorf("execx: scratch home: %w", err)
		}
	}
	scratch, err := os.MkdirTemp("", "kiln-confine-*")
	if err != nil {
		return c, noop, fmt.Errorf("execx: scratch home: %w", err)
	}
	if err := goTelemetryOff(scratch); err != nil {
		removeScratch(scratch)
		return c, noop, fmt.Errorf("execx: scratch home: %w", err)
	}
	out := c
	out.Env = confinedEnv(env, scratch, c.Confine.Writable)
	if lookupEnv(env, "RUSTUP_HOME") == "" {
		if home := lookupEnv(env, "HOME"); filepath.IsAbs(home) {
			if info, err := os.Stat(filepath.Join(home, ".rustup")); err == nil && info.IsDir() {
				out.Env = append(out.Env, "RUSTUP_HOME="+filepath.Join(home, ".rustup"))
			}
		}
	}
	return out, func() { removeScratch(scratch) }, nil
}

func granted(path string, writable []string) bool {
	for _, w := range writable {
		if contains(w, path) {
			return true
		}
	}
	return false
}

// confine rewrites c into a run of this binary, which applies the plan and
// then becomes the command. It returns the command unchanged when the mode
// and the kernel say not to confine, and a cleanup that removes the scratch.
func confine(c Cmd, resolved string, env []string) (Cmd, func(), error) {
	noop := func() {}
	mode, err := ParseConfineMode(os.Getenv(confineModeEnv))
	if err != nil {
		return c, noop, err
	}
	switch {
	case mode == ConfineOff:
		return c, noop, nil
	case !LandlockAvailable() && mode == ConfineRequired:
		return c, noop, ErrConfineUnavailable
	case !LandlockAvailable():
		return scratchHome(c, env)
	}

	self, err := os.Executable()
	if err != nil {
		return c, noop, fmt.Errorf("execx: confine: locate kiln itself: %w", err)
	}
	for _, w := range c.Confine.Writable {
		if err := os.MkdirAll(w, 0o700); err != nil {
			return c, noop, fmt.Errorf("execx: confine: %w", err)
		}
	}
	scratch, err := os.MkdirTemp("", "kiln-confine-*")
	if err != nil {
		return c, noop, fmt.Errorf("execx: confine: %w", err)
	}
	cleanup := func() { removeScratch(scratch) }
	if err := goTelemetryOff(scratch); err != nil {
		cleanup()
		return c, noop, fmt.Errorf("execx: confine: %w", err)
	}

	home, _ := os.UserHomeDir()
	plan, err := c.Confine.plan(resolved, c.Args, env, scratch, home)
	if err != nil {
		cleanup()
		return c, noop, err
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		cleanup()
		return c, noop, fmt.Errorf("execx: confine: %w", err)
	}

	out := c
	out.Name = self
	out.Args = nil
	out.Env = append(confinedEnv(env, scratch, c.Confine.Writable), confinePlanEnv+"="+string(raw))
	return out, cleanup, nil
}

// goTelemetryOff turns Go's telemetry off in a scratch HOME. In a HOME of
// its own the first go command starts its telemetry child in a session of
// its own, which writes into HOME after go exited: the scratch came back
// after removeScratch, a folder left behind for every run. With the mode
// file saying off, go starts no child. Go reads it from its config dir:
// HOME/Library/Application Support on macOS, XDG_CONFIG_HOME (the
// scratch's .config, confinedEnv) elsewhere.
func goTelemetryOff(scratch string) error {
	dir := filepath.Join(scratch, ".config")
	if runtime.GOOS == "darwin" || runtime.GOOS == "ios" {
		dir = filepath.Join(scratch, "Library", "Application Support")
	}
	dir = filepath.Join(dir, "go", "telemetry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("go telemetry off: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mode"), []byte("off"), 0o600); err != nil {
		return fmt.Errorf("go telemetry off: %w", err)
	}
	return nil
}

// removeScratch deletes the scratch directory, including the read-only
// directories the Go module cache leaves behind.
func removeScratch(dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(path, 0o700) //nolint:gosec // our own scratch, about to be deleted
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}
