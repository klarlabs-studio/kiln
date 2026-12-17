// Package runnerid derives the runner identity a tree-scoped warden proof is
// bound to (#191, warden ADR 0010 §4).
//
// warden fingerprints what it can see of a gate: the tree, the resolved
// policy, the executables a step's command line names, the platform. It
// cannot see what those executables start (make starts go), the environment
// (GOFLAGS, KILN_ISOLATED), the Go cache a run reads, or how kiln prepared
// the worktree (prove.setup, services). The runner identity covers that, and
// a hand-picked stable name such as "kiln/netrun" would not: warden ADR 0010 makes
// a digest of the box's configuration, toolchain and environment a Kiln
// precondition. Any change to them changes the identity, and warden then
// refuses the reuse, which costs one gate run and nothing else.
//
// The digest is taken over:
//   - kiln's version and the platform;
//   - the environment the gate runs with under the run's isolation policy,
//     so a same-repo pull request's gate (no secrets, the untrusted Go cache,
//     KILN_ISOLATED=1) is a different runner from a push's. Secret-named
//     variables count by name only: their values never reach the digest, which
//     ends up in a note anyone can read. Per-session variables (a terminal's,
//     a shell level, kiln's log level) are left out;
//   - the content of the warden binary and of the toolchain front ends on
//     PATH (go, git, node, python3, …), and which of them are absent;
//   - the pipeline's prove section and service definitions.
package runnerid

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// Prefix starts every identity, naming the scheme so a later derivation can
// never collide with this one.
const Prefix = "kiln-runner-v1:sha256:"

// DefaultTools are the toolchain front ends whose binaries are pinned by
// content. A gate's step names some of these itself, which warden probes; the
// rest are what those start in turn (make runs go, npm runs node), which only
// this identity covers. One that is not installed counts as absent, so one
// that appears changes the identity too.
var DefaultTools = []string{
	"sh", "bash", "git", "make", "just",
	"go", "gofmt",
	"node", "npm", "npx", "pnpm", "yarn", "bun", "deno",
	"python3", "pip3", "uv", "poetry",
	"cargo", "rustc",
	"java", "mvn", "gradle",
	"docker",
}

// Identity computes runner identities for one box.
type Identity struct {
	// KilnVersion is the running kiln's version.
	KilnVersion string
	// Platform is GOOS/GOARCH of the box.
	Platform string
	// Warden is the warden binary, a name on PATH or a path.
	Warden string
	// Nox is the nox binary, pinned only when the pipeline runs it.
	Nox string
	// Tools are toolchain names resolved on PATH and pinned by content.
	Tools []string
	// Environ is the environment the gate runs with under policy, without
	// the per-run service addresses (those are fresh ports each run; the
	// service definitions are hashed instead).
	Environ func(policy isolation.Policy) []string
	// LookPath resolves a binary name.
	LookPath func(name string) (string, error)
}

// For returns the identity of a gate under pipeline and policy. An error
// means some input could not be read: the caller proves under the commit key
// rather than bind a proof to an identity that does not describe the box.
func (i Identity) For(p config.Pipeline, policy isolation.Policy) (string, error) {
	doc, err := i.document(p, policy)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(doc)
	return Prefix + hex.EncodeToString(sum[:]), nil
}

// document is the canonical JSON the identity hashes. encoding/json sorts
// map keys, so neither the environment's order nor the tool list's matters.
func (i Identity) document(p config.Pipeline, policy isolation.Policy) ([]byte, error) {
	if i.Environ == nil || i.LookPath == nil {
		return nil, errors.New("runnerid: no environment or path lookup configured")
	}
	tools, err := i.tools(p)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Scheme   string                    `json:"scheme"`
		Kiln     string                    `json:"kiln"`
		Platform string                    `json:"platform"`
		Env      map[string]string         `json:"env"`
		Tools    map[string]string         `json:"tools"`
		Prove    config.Prove              `json:"prove"`
		Services map[string]config.Service `json:"services"`
	}{
		Scheme: Prefix, Kiln: i.KilnVersion, Platform: i.Platform,
		Env: environment(i.Environ(policy)), Tools: tools,
		Prove: p.Prove, Services: p.Services,
	})
}

// tools pins each binary by its resolved path and the SHA-256 of its content.
// warden must be there: a gate without it has no proof to bind. Any other
// tool may be absent, and is recorded as such.
func (i Identity) tools(p config.Pipeline) (map[string]string, error) {
	out := map[string]string{}
	warden, err := i.pin(i.Warden)
	if err != nil {
		return nil, fmt.Errorf("runnerid: warden: %w", err)
	}
	out["warden"] = warden
	names := slices.Clone(i.Tools)
	if p.Prove.Nox && i.Nox != "" {
		names = append(names, i.Nox)
	}
	for _, name := range names {
		path, err := i.LookPath(name)
		if err != nil {
			out[name] = "absent"
			continue
		}
		pin, err := pinFile(path)
		if err != nil {
			return nil, fmt.Errorf("runnerid: %s: %w", name, err)
		}
		out[name] = pin
	}
	return out, nil
}

func (i Identity) pin(name string) (string, error) {
	path, err := i.LookPath(name)
	if err != nil {
		return "", err
	}
	return pinFile(path)
}

// pinFile is "<resolved path> sha256:<content digest>". The resolved path
// counts as well as the content: a Homebrew upgrade moves the link target.
func pinFile(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	f, err := os.Open(real)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return real + " sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// environment is the gate's environment as the identity counts it.
func environment(environ []string) map[string]string {
	out := make(map[string]string, len(environ))
	for _, kv := range environ {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || name == "" || volatile(name) {
			continue
		}
		if execx.IsSecretVar(name) {
			// Present or not can change what a gate does; the value is a
			// credential and must not be derivable from a public note.
			value = "<set>"
		}
		out[name] = value
	}
	return out
}

// volatileNames differ between two runs of the same box without changing
// anything a gate does: a terminal's session, a shell's depth, kiln's own
// log verbosity. Everything not listed counts, which is the safe direction.
var volatileNames = map[string]bool{
	"_": true, "PWD": true, "OLDPWD": true, "SHLVL": true,
	"TERM": true, "TERM_PROGRAM": true, "TERM_PROGRAM_VERSION": true, "TERM_SESSION_ID": true,
	"COLORTERM": true, "COLUMNS": true, "LINES": true, "WINDOWID": true,
	"SECURITYSESSIONID": true, "LaunchInstanceID": true,
	"XPC_SERVICE_NAME": true, "XPC_FLAGS": true,
	"__CF_USER_TEXT_ENCODING": true, "__CFBundleIdentifier": true,
	"SSH_CLIENT": true, "SSH_CONNECTION": true, "SSH_TTY": true,
	"TMUX": true, "TMUX_PANE": true, "STY": true,
	"INVOCATION_ID": true, "JOURNAL_STREAM": true, "MANAGERPID": true, "SYSTEMD_EXEC_PID": true,
	"KILN_LOG_LEVEL": true,
}

func volatile(name string) bool {
	return volatileNames[name] || strings.HasPrefix(name, "ITERM_") || strings.HasPrefix(name, "LC_TERMINAL")
}
