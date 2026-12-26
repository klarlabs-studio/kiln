// Package execx is Kiln's subprocess seam.
//
// Kiln is, at heart, a program that runs other programs: git, warden, nox,
// docker, cosign. Routing all of that through one narrow interface buys three
// things — unit tests that never fork a process, one place where a missing
// binary produces the same clear message, and one place where the environment
// handed to an untrusted child is scrubbed.
package execx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Cmd is one subprocess invocation.
type Cmd struct {
	// Name is the binary, resolved through PATH.
	Name string
	Args []string
	// Dir is the working directory. Empty means the caller's own, which is
	// almost always wrong for Kiln — prove and publish both run inside a
	// disposable worktree.
	Dir string
	// Env replaces the child's whole environment when non-nil. Nil inherits
	// the parent's. Fork-PR work passes Scrub(os.Environ()).
	Env []string
	// Stdin, when set, is piped to the child.
	Stdin io.Reader
	// Stdout and Stderr, when set, additionally receive the streams live. The
	// captured copies in Result are produced either way, so a caller can both
	// stream progress to a terminal and inspect the output afterwards.
	Stdout io.Writer
	Stderr io.Writer
	// Confine, when set, runs the command under Landlock: it may write only
	// its worktree and what the Confinement names. Set for every command
	// from a run that holds no secrets. See Confinement for what it covers.
	Confine *Confinement
	// ExtraFiles are passed to the child as fd 3, 4, … and to no other
	// process. kiln uses one to hand cosign a repository signing key through
	// a pipe, read once, instead of an environment variable every process of
	// the user can read, or a file (ADR 0012). Refused with Confine: an
	// untrusted command never gets one.
	ExtraFiles []*os.File
	// SensitiveStdout sends stdout only to Stdout, which must be set: it is
	// kept out of Result and out of any error, both of which callers log and
	// the ledger keeps. For a command that prints a secret.
	SensitiveStdout bool
}

// String renders the command for logs and error messages. It prints arguments
// verbatim; nothing Kiln passes on a command line is a secret (credentials
// reach docker and cosign through the environment and the keychain), so there
// is nothing here to redact.
func (c Cmd) String() string {
	if len(c.Args) == 0 {
		return c.Name
	}
	args := make([]string, len(c.Args))
	for i, a := range c.Args {
		args[i] = redactKeyMaterial(a)
	}
	return c.Name + " " + strings.Join(args, " ")
}

// redactKeyMaterial replaces an argument that is a private key with a marker.
//
// This rendering is what reaches the retry warnings, the publish error, stderr
// and the `error` field of the run record in .kiln/state.json — a git-tracked
// file. An operator who set KILN_COSIGN_KEY to a PEM body rather than a path
// had the key written to all four, one `git add -A` from being committed (#56).
//
// envconfig.ValidateCosignKey refuses that value before anything runs, which
// is the better fix because it keeps the material out of the process
// entirely. This is the second line: it covers any path that does not go
// through Load — a library caller passing Options.Env, a future flag — and
// costs nothing.
//
// Only material is redacted, not references. A file path, a KMS URI or a
// warden key fingerprint is not secret, and blanking them would remove the
// evidence that the RIGHT key was used, which several tests check and an
// operator debugging a signing failure needs.
func redactKeyMaterial(arg string) string {
	trimmed := strings.TrimSpace(arg)
	for _, p := range []string{"-----BEGIN", "LS0tLS1CRUdJTi"} {
		if strings.HasPrefix(trimmed, p) {
			return "[REDACTED key material]"
		}
	}
	return arg
}

// Result is what a finished subprocess left behind.
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
	// PeakRSS is the peak resident memory, in bytes, of the largest process
	// among the command and the descendants it waited for, as the kernel
	// accounted the wait (#192): not the sum of the tree. Zero when unknown
	// (the command never started, or the platform does not report it).
	// Containers run by a daemon are not the command's descendants and are
	// not in it. On Linux a small figure is an upper bound, "at most": a
	// child's peak starts at the peak of the process that started it (the
	// address space Go's fork shares until exec), so it is never below
	// what kiln held then, however little the command used.
	PeakRSS int64
}

// Output is the trimmed stdout, which is what every caller that reads a value
// out of a command actually wants.
func (r Result) Output() string { return strings.TrimSpace(r.Stdout) }

// Runner executes commands.
type Runner interface {
	// Run executes c to completion. A non-zero exit is reported as an
	// *ExitError, not as a bare Result: callers that care about the
	// distinction use errors.As, and callers that do not get a failure by
	// default. That is the fail-closed default this codebase wants — a
	// forgotten error check must never read as success.
	Run(ctx context.Context, c Cmd) (Result, error)
	// LookPath reports whether a binary is on PATH.
	LookPath(name string) (string, error)
}

// ExitError reports a command that ran and failed.
type ExitError struct {
	Cmd  string
	Code int
	// Signal is the signal that ended the command, when one did (Code is
	// then -1): one kiln did not send, since a command kiln cancels or times
	// out is reported as its context's error (#332). Zero otherwise.
	Signal   int
	Stderr   string
	Combined string
}

func (e *ExitError) Error() string {
	msg := e.Summary()
	if detail := strings.TrimSpace(e.Stderr); detail != "" {
		msg += ": " + lastLines(detail, 5)
	}
	return msg
}

// Summary is the failure without the command's own output: what ran and how it
// exited, and nothing the subprocess chose to print.
//
// Error() carries the stderr tail because a person reading a terminal needs
// it. Summary exists for everywhere that text is KEPT rather than shown —
// see Summarize and the run ledger.
func (e *ExitError) Summary() string {
	if e.Signal != 0 {
		return fmt.Sprintf("%s: killed by signal %d (%s)", e.Cmd, e.Signal, signalName(e.Signal))
	}
	return fmt.Sprintf("%s: exit %d", e.Cmd, e.Code)
}

// KilledBy reports the signal that ended the command err describes, when a
// signal did: the command reached no verdict of its own (#332).
func KilledBy(err error) (int, bool) {
	var ee *ExitError
	if errors.As(err, &ee) && ee.Signal != 0 {
		return ee.Signal, true
	}
	return 0, false
}

// ExitCode extracts a subprocess exit code from err, reporting ok=false if err
// is not a subprocess failure. Provenance verification uses this: `warden
// verify` communicates its verdict through the exit code, so "exited 1" and
// "could not be executed" must not be confused.
func ExitCode(err error) (int, bool) {
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code, true
	}
	return 0, false
}

// NotFoundError reports a binary that is not installed. Kiln turns this into a
// phase failure rather than a skip: a missing `warden` means the gate did not
// run, and a gate that did not run has not passed.
type NotFoundError struct {
	Name string
	Hint string
}

func (e *NotFoundError) Error() string {
	msg := fmt.Sprintf("%s not found on PATH", e.Name)
	if e.Hint != "" {
		msg += ": " + e.Hint
	}
	return msg
}

// StopGrace is how long a cancelled command's processes have, after SIGTERM,
// to clean up before they are killed. Long enough for a task to tear down the
// docker compose stack it started; short enough that a phase timeout still
// bounds the run.
const StopGrace = time.Minute

// System is the real Runner.
type System struct {
	// pinned are binaries resolved once, by Resolve, to the absolute path
	// they had then. A run looks them up here, not on PATH (#167).
	pinned map[string]string
}

// NewSystem returns a Runner backed by os/exec, resolving every command
// through PATH when it runs.
func NewSystem() System { return System{} }

// Resolve returns a Runner that runs the named binaries from the absolute
// paths PATH gives them now, whatever appears on PATH later (#167).
//
// A box's PATH puts directories its user can write ahead of /usr/bin, and an
// untrusted gate runs as that user. Resolved at boot, before any run, a `git`
// a gate drops there afterwards is not what kiln itself starts. A name that
// is not found now is left to be looked up, and reported, when it runs.
func Resolve(names ...string) System {
	s := System{pinned: map[string]string{}}
	for _, name := range names {
		if name == "" {
			continue
		}
		if path, err := exec.LookPath(name); err == nil {
			if abs, err := filepath.Abs(path); err == nil {
				s.pinned[name] = abs
			}
		}
	}
	return s
}

// Resolved are the absolute paths Resolve pinned, sorted and without
// repeats.
func (s System) Resolved() []string {
	out := make([]string, 0, len(s.pinned))
	for _, path := range s.pinned {
		if !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

func (s System) LookPath(name string) (string, error) {
	if path, ok := s.pinned[name]; ok {
		return path, nil
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return "", &NotFoundError{Name: name}
	}
	return path, nil
}

func (s System) Run(ctx context.Context, c Cmd) (Result, error) {
	if c.Name == "" {
		return Result{}, errors.New("execx: no command")
	}
	resolved, err := s.LookPath(c.Name)
	if err != nil {
		return Result{}, err
	}
	if c.SensitiveStdout && c.Stdout == nil {
		return Result{}, fmt.Errorf("%s: execx: sensitive output needs a writer", c.String())
	}
	if len(c.ExtraFiles) > 0 && c.Confine != nil {
		return Result{}, fmt.Errorf("%s: execx: a confined command is never handed a file", c.String())
	}
	env := c.Env
	if env == nil {
		env = os.Environ()
	}
	// shown keeps the command's own name for errors and logs, whatever
	// confinement turns the process into.
	shown := c
	if c.Confine != nil {
		confined, cleanup, err := confine(c, resolved, env)
		if err != nil {
			return Result{}, fmt.Errorf("%s: %w", c.String(), err)
		}
		defer cleanup()
		if confined.Name != c.Name {
			resolved = confined.Name
		}
		// A command confinement left as it was keeps the environment it
		// had: a nil Env is the inherited one, not an empty one.
		c = confined
		if confined.Env != nil {
			env = confined.Env
		}
	}

	// The path resolved above, not the name: exec would look the name up on
	// PATH again, past a binary Resolve pinned.
	cmd := exec.CommandContext(ctx, resolved, c.Args...) //nolint:gosec // the binary set is fixed by Kiln, not by repo content
	cmd.Args[0] = c.Name
	cmd.Dir = c.Dir
	// Hooks and fsmonitor are off for every child, so nothing a fork's
	// gate planted in the box clone's .git runs later (#141). And no child
	// falls back to the operator's kubeconfig and its context (#181).
	cmd.Env = ChildEnv(env)
	cmd.Stdin = c.Stdin
	cmd.ExtraFiles = c.ExtraFiles

	var stdout, stderr bytes.Buffer
	cmd.Stdout = tee(&stdout, c.Stdout)
	if c.SensitiveStdout {
		cmd.Stdout = c.Stdout
	}
	cmd.Stderr = tee(&stderr, c.Stderr)

	ownGroup(cmd)
	err = cmd.Run()
	reapGroup(cmd)
	res := Result{Stdout: stdout.String(), Stderr: stderr.String(), PeakRSS: peakRSSOf(cmd.ProcessState)}
	if err == nil {
		return res, nil
	}
	// A cancelled command that cleaned up on SIGTERM exits non-zero by its own
	// hand. That is still the cancellation, not a verdict about its subject.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return res, fmt.Errorf("%s: %w", shown.String(), ctxErr)
	}

	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.ExitCode = ee.ExitCode()
		return res, &ExitError{
			Cmd:      shown.String(),
			Code:     res.ExitCode,
			Signal:   signalOf(ee),
			Stderr:   res.Stderr,
			Combined: res.Stdout + res.Stderr,
		}
	}
	// Context cancellation and start failures land here. They are not verdicts
	// about the command's subject, so they must not be reported as one.
	return res, fmt.Errorf("%s: %w", shown.String(), err)
}

func tee(capture *bytes.Buffer, live io.Writer) io.Writer {
	if live == nil {
		return capture
	}
	return io.MultiWriter(capture, live)
}

// secretMarkers are substrings that identify a credential-bearing variable by
// convention. A denylist rather than an allowlist is a deliberate trade: an
// allowlist would be tighter, but it would also break every build that needs
// an ordinary variable Kiln has never heard of, and an operator who works
// around the isolation is worse off than one whose unusual secret name slipped
// through. The explicit names below cover the ones Kiln itself introduces.
var secretMarkers = []string{
	"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "APIKEY", "API_KEY",
	"PRIVATE_KEY", "ACCESS_KEY", "SESSION_KEY", "AUTH",
}

// secretNames are dropped whole, either because they do not match a marker or
// because they are worth naming for the reader.
var secretNames = map[string]bool{
	"GITHUB_TOKEN": true,
	"GH_TOKEN":     true,
	"KILN_TOKEN":   true,
	// The token a trusted gate's git pushes the note with (#193).
	"KILN_GIT_TOKEN":      true,
	"KILN_WEBHOOK_SECRET": true,
	// The trusted-key list is not itself a secret, but a fork head that can
	// read it learns exactly which signature to try to forge.
	"KILN_TRUSTED_KEYS": true,
	// Likewise the retired keys (#323): each names a signer whose proofs
	// are still lent, and up to which commit.
	"KILN_RETIRED_KEYS": true,
	// A keychain account, not the identity; a fork head that can read it
	// learns which item to ask for (ADR 0012, S3).
	"KILN_SIGNING_IDENTITY": true,
	// sops's own ways to an age identity: the identity, a file holding it,
	// and a command that prints it. Each opens every repository key
	// encrypted to it (ADR 0012). SOPS_AGE_RECIPIENTS is public and stays.
	"SOPS_AGE_KEY":      true,
	"SOPS_AGE_KEY_FILE": true,
	"SOPS_AGE_KEY_CMD":  true,
	// Agent forwarding is a live credential, not a value.
	"SSH_AUTH_SOCK": true,
	// Registry and signing material.
	"DOCKER_AUTH_CONFIG":             true,
	"DOCKER_CONFIG":                  true,
	"COSIGN_KEY":                     true,
	"COSIGN_PRIVATE_KEY":             true,
	"REGISTRY_USERNAME":              true,
	"REGISTRY_PASSWORD":              true,
	"AWS_ACCESS_KEY_ID":              true,
	"AWS_SECRET_ACCESS_KEY":          true,
	"AWS_SESSION_TOKEN":              true,
	"GOOGLE_APPLICATION_CREDENTIALS": true,
	"AZURE_CLIENT_SECRET":            true,
	"NPM_TOKEN":                      true,
	// Paths to credential files. The value is not the secret; the file it
	// names is, and a command that can read the path can read the file.
	"KUBECONFIG":                  true,
	KubeconfigOptIn:               true,
	"KUBE_CONFIG_PATH":            true,
	"KUBE_CONFIG_PATHS":           true,
	"NETRC":                       true,
	"GNUPGHOME":                   true,
	"NPM_CONFIG_USERCONFIG":       true,
	"DOCKER_CERT_PATH":            true,
	"DOCKER_TLS_CERTDIR":          true,
	"AWS_SHARED_CREDENTIALS_FILE": true,
	"AWS_CONFIG_FILE":             true,
	"SSL_KEY_FILE":                true,
}

// secretSuffixes name values that carry a credential inside them: a
// connection string holds its password (postgres://user:pass@host), and a
// *_PEM holds key material. Service URLs a gate needs are not affected: kiln
// adds them after the scrub.
var secretSuffixes = []string{"_URL", "_URI", "_DSN", "_PEM"}

// Scrub removes credential-bearing variables from an environment.
//
// This is what "fork PRs never see secrets" means in practice. The prove phase
// executes code authored on the pull request head; whatever that code does, it
// must not be able to read a registry password out of its own environment and
// exfiltrate it.
func Scrub(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if IsSecretVar(name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// IsSecretVar reports whether a variable name looks like a credential.
func IsSecretVar(name string) bool {
	upper := strings.ToUpper(name)
	if secretNames[upper] {
		return true
	}
	for _, suffix := range secretSuffixes {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	for _, marker := range secretMarkers {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

// ScrubbedEnviron is Scrub applied to this process's environment.
func ScrubbedEnviron() []string { return Scrub(os.Environ()) }

// lastLines keeps the tail of a subprocess's output. Build tools are verbose
// and the actionable line is nearly always the last one, so an error that
// quoted everything would bury the answer it is trying to give.
func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "; ")
	}
	return "… " + strings.Join(lines[len(lines)-n:], "; ")
}
