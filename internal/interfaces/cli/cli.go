// Package cli is Kiln's primary surface.
//
// The engine runs in-process and the process exits. There is no daemon to keep
// alive, no runner to register and no queue to drain: `kiln run` is one build,
// `kiln watch --once` is one cron tick. That is a deliberate operational
// choice — the cheapest thing to run reliably is a program that finishes.
//
// Two conventions hold throughout. Structured logs go to stderr, always, so
// `kiln mcp serve` can own stdout for JSON-RPC. And every long-running command
// is bound to a signal-cancelled context, so Ctrl-C tears down worktrees
// instead of leaking them.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
	"go.klarlabs.de/kiln/internal/infrastructure/updatecheck"
)

// ExitCode communicates the outcome to a shell and to cron.
//
// The split matters for automation: a gate that rejected a change (2) is a
// normal, expected outcome that a human must look at, while a misconfigured
// pipeline (3) is something a machine should alert on. Collapsing both into 1
// would make "the build is broken" indistinguishable from "the code is wrong".
const (
	ExitOK     = 0
	ExitError  = 1
	ExitFailed = 2
	ExitConfig = 3
	ExitUsage  = 64
)

// IO is where a command reads and writes. Tests substitute buffers.
type IO struct {
	Out io.Writer
	Err io.Writer

	checkUpdate func(context.Context, string) updatecheck.Result
}

// Stdio is the process's own streams.
func Stdio() IO { return IO{Out: os.Stdout, Err: os.Stderr, checkUpdate: stdioUpdate} }

// printf, print and errf write a command's human-readable output.
//
// They drop the write error, deliberately and in one place rather than at
// several dozen call sites. There is nowhere left to report a failed write to
// stdout — and more to the point, a run that built and signed a correct
// artifact must not be recorded as failed because the operator piped it
// through `head`. The artifact is the deliverable; this text is the narration.
func (o IO) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(o.Out, format, args...)
}

func (o IO) print(s string) { _, _ = fmt.Fprint(o.Out, s) }

func (o IO) errf(format string, args ...any) {
	_, _ = fmt.Fprintf(o.Err, format, args...)
}

const usage = `kiln — signed-artifact factory

Warden proves a commit. Kiln turns that commit into a signed container image.
RollOps is the only thing allowed to ship it.

Usage:
  kiln version [--json]                 print version, commit and build date
  kiln init [--force]                   write a .kiln.yaml for this repository
  kiln login [--status | --logout]      store a GitHub token in the OS keychain
  kiln app create --key-file P [--org O] register your own GitHub App for kiln
  kiln box install [--every 5m]         schedule this repository on this machine
  kiln doctor [--config-only] [--json]   validate configuration and toolchain
  kiln run --sha S --event E [flags]    build one commit
  kiln watch [--once | --every D]       discover and build new refs
  kiln watch --repos /srv/*             the same, across a fleet, from one process
  kiln poll [--once | --every D]        watch, restricted to the tracked branch
  kiln status [run-id]                  show the latest run, or a named one
  kiln attest --subject S --commit C    emit provenance for an artifact built elsewhere
  kiln verify <ref> [--key k]           check a published artifact's whole chain
  kiln prune [--dry-run]                reclaim local docker disk for this pipeline
  kiln signing identity|recipient|init per-repository signing keys (ADR 0012)
  kiln mcp serve                        MCP server over stdio

Run flags:
  --sha S        commit to build; "HEAD" and other commit-ish values are resolved
  --event E      pull_request, push or tag
  --fork         treat the head as untrusted (implied when no --pr or no github credentials)
  --ref R        ref the commit was found on, e.g. refs/heads/main
  --pr N         pull request number, for fork status; read from --ref refs/pull/N/head
  --dir D        repository directory (default: the working directory)
  --pipeline P   pipeline file (default: <dir>/.kiln.yaml)

Environment:
  KILN_DB              run ledger path (default .kiln/state.json)
  KILN_DRY=1           plan tags; call neither docker nor cosign
  KILN_WARDEN          warden binary name
  KILN_NOX             nox binary name
  KILN_TRUSTED_KEYS    signer keys that permit a provenance skip
  KILN_RETIRED_KEYS    retired signers, fingerprint@last_signed, whose proofs
                       stay lent up to that commit (tree and equivalent keys)
  GITHUB_TOKEN         checks and pull request lookup
  KILN_LOG_LEVEL       debug, info, warn or error

Verify flags:
  --policy P        verification policy file (the rules in your repository)
  --key K[,K2]      cosign public key(s); several while a key rotates; omit for keyless
  --identity I      certificate identity to require, with --issuer
  --trusted-root R  Sigstore trusted root for a private transparency log
  --dir D           local clone, so the warden note on the source commit is read
  --bundle B        verify offline from a 'cosign save --dir' copy; needs a pinned trusted root

Kiln never deploys. Deployment belongs to RollOps.
`

// Main dispatches one command and returns a process exit code.
func Main(ctx context.Context, args []string, io IO) int {
	if len(args) == 0 {
		io.errf("%s", usage)
		return ExitUsage
	}

	command, rest := args[0], args[1:]
	// A box that runs as its own user names its log here rather than in its
	// unit, so that no init system opens it as root (ADR 0015).
	if path := os.Getenv("KILN_BOX_LOG"); path != "" && (command == "watch" || command == "poll") {
		if err := redirectToBoxLog(path); err != nil {
			io.errf("kiln: %v\n", err)
			return ExitConfig
		}
	}
	switch command {
	case "version", "--version", "-v":
		runVersion(ctx, rest, io)
		return ExitOK

	case "help", "--help", "-h":
		io.print(usage)
		return ExitOK

	default:
		run, ok := commands[command]
		if ok {
			return report(io, run(ctx, rest, io))
		}
		io.errf("kiln: unknown command %q\n\n", command)
		io.errf("%s", usage)
		return ExitUsage
	}
}

// command is one `kiln <name>`.
type command func(ctx context.Context, args []string, io IO) error

// commands are the subcommands Main dispatches, besides version and help.
// A table, so the MCP parity test can see every one (mcpparity.go).
var commands = map[string]command{
	"login":  runLogin,
	"app":    runApp,
	"init":   runInit,
	"box":    runBox,
	"doctor": runDoctor,
	"run":    runRun,
	"watch": func(ctx context.Context, args []string, io IO) error {
		return runWatch(ctx, args, io, false)
	},
	"poll": func(ctx context.Context, args []string, io IO) error {
		return runWatch(ctx, args, io, true)
	},
	"status":  runStatus,
	"retry":   runRetry,
	"attest":  runAttest,
	"verify":  runVerify,
	"prune":   runPrune,
	"signing": runSigning,
	"mcp":     runMCP,
}

// commandNames is every name Main answers to, sorted.
func commandNames() []string {
	names := []string{"version", "help"}
	for name := range commands {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// exitError carries a specific exit code out of a command.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func failWith(code int, format string, args ...any) error {
	return &exitError{code: code, err: fmt.Errorf(format, args...)}
}

// wrapExit tags an existing error with an exit code, preserving its chain.
func wrapExit(code int, err error) error {
	if err == nil {
		return nil
	}
	return &exitError{code: code, err: err}
}

// report turns a command's error into an exit code and a message.
//
// Cancellation is not a failure: Ctrl-C on a watch loop is how an operator
// stops it, and printing "error: context canceled" would suggest something
// went wrong.
func report(io IO, err error) int {
	switch {
	case err == nil:
		return ExitOK
	case errors.Is(err, context.Canceled):
		return ExitOK
	}

	io.errf("kiln: %v\n", err)

	var exit *exitError
	if errors.As(err, &exit) {
		return exit.code
	}
	return ExitError
}

// ExitBusy reports that another kiln process holds the repository, or that
// the machine did not admit the build within the wait: every build slot stayed
// taken, or the load stayed at or above KILN_ADMIT_LOAD.
//
// Distinct from ExitError because it is not a fault: on a cron schedule an
// overlap is expected, and an operator alerting on failures should not be
// paged because a build took longer than the interval.
const ExitBusy = 75

// ExitNotReady reports a box that cannot build right now — too little free
// disk. EX_UNAVAILABLE rather than ExitFailed, because no commit failed and
// an operator alerting on red builds should look at the machine, not at a
// pull request.
const ExitNotReady = 69

// withRepoLock runs fn holding the repository lock.
//
// Every command that fetches, builds or writes the ledger goes through here.
// Read-only commands — status, doctor, verify — deliberately do not: they must
// stay usable while a build is running, which is exactly when an operator
// wants to look.
//
// On a user other boxes run as too (KILN_SHARED_USER=1) the user's run lock
// comes first, before the repository lock and so before any fetch, and is
// held until fn ends (ADR 0017 amendment 1). A busy user lock is onBusy's,
// like a busy repository: a box's tick keeps its turn and exits.
func withRepoLock(dir, command string, onBusy func(fmt.Stringer) error, fn func() error) error {
	release, err := takeUserLock(dir, command)
	if errors.Is(err, ports.ErrUserBusy) {
		return onBusy(userBusy{err})
	}
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	defer release()

	l, err := lock.TryAcquire(lock.PathFor(dir), command)
	if errors.Is(err, lock.ErrBusy) {
		return onBusy(lock.ReadHolder(lock.PathFor(dir)))
	}
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	defer func() { _ = l.Release() }()

	return fn()
}

// newFlagSet builds a flag set that reports usage errors through the command's
// own stream rather than the global one.
func newFlagSet(name string, io IO) *flag.FlagSet {
	fs := flag.NewFlagSet("kiln "+name, flag.ContinueOnError)
	fs.SetOutput(io.Err)
	return fs
}

// parseInterval reads a --every value.
func parseInterval(s string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("--every %q is not a duration (try 1m, 30s, 5m): %w", s, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--every must be positive, got %s", d)
	}
	return d, nil
}

// userBusy is a busy user run lock, as onBusy is told: who holds it, or
// whose turn it is.
type userBusy struct{ err error }

func (u userBusy) String() string { return u.err.Error() }

// busyErr is the error for a busy lock: the repository's, or the user's.
func busyErr(h fmt.Stringer) error {
	if u, ok := h.(userBusy); ok {
		return u.err
	}
	return fmt.Errorf("%w: %s", lock.ErrBusy, h)
}

// takeUserLock takes the user's run lock on a shared user, and returns its
// release. Elsewhere it takes nothing.
var takeUserLock = func(dir, command string) (func(), error) {
	if !envconfig.SharedUserMarked() {
		return func() {}, nil
	}
	u, err := lock.ForThisUser()
	if err != nil {
		return nil, err
	}
	u.Every = envconfig.Load().TickEvery
	u.Boxes = func() []string { return markedBoxDirs(u.User) }
	h, err := u.Acquire(filepath.Clean(dir), command)
	if err != nil {
		return nil, err
	}
	return func() { _ = h.Release() }, nil
}

// markedBoxDirs are the directories of the boxes whose system unit runs as
// user and carries KILN_SHARED_USER=1: the boxes that hold turns for the
// user's run lock. Read from root's units, which no run writes; a unit that
// cannot be read holds no turn.
func markedBoxDirs(user string) []string {
	units, err := listSystemUnits(boxSystemUnitDirs)
	if err != nil {
		return nil
	}
	var dirs []string
	for _, unit := range units {
		if runAs, err := unitUser(unit); err != nil || runAs != user {
			continue
		}
		if env, err := unitEnvironment(unit); err != nil || env[sharedUserVar] != "1" {
			continue
		}
		if dir, err := unitWorkdir(unit); err == nil && filepath.IsAbs(dir) {
			dirs = append(dirs, filepath.Clean(dir))
		}
	}
	return dirs
}
