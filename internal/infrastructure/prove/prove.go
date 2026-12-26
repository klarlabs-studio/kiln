// Package prove runs the source gate on a commit.
//
// Kiln does not decide what "passing" means — `.warden.yaml` does. This
// package's whole job is to put Warden in front of the right tree with the
// right environment and report what it said. Everything interesting about
// which checks run, in what order, and with what verdict lives in Warden.
//
// Two properties are enforced here and nowhere else:
//
//   - The gate runs against a disposable checkout of the exact commit, never
//     the operator's working copy.
//   - On a fork pull request the gate runs with a scrubbed environment,
//     because proving means executing attacker-authored code.
package prove

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/freshcache"
	"go.klarlabs.de/kiln/internal/infrastructure/gocache"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// Warden is the real prover: a disposable worktree plus
// `warden run pre-push --attest-only` plus an optional `nox scan`.
type Warden struct {
	Runner execx.Runner
	// WardenBin and NoxBin are the executables (KILN_WARDEN, KILN_NOX).
	WardenBin string
	NoxBin    string
	// GoCache is the kiln-owned Go build cache the gate's children use, or
	// empty to leave GOCACHE as the environment has it. See package gocache.
	GoCache string
	// FreshDir is where a gate with secrets makes its own empty caches
	// (isolation.Policy.FreshCaches, #339); empty is the system's temporary
	// directory, where worktree.Reap collects a set a killed run left.
	FreshDir string
	// Filters are the filter drivers its checkout may run (#238).
	Filters worktree.Filters
	// OwnRepositories, when set, replaces the platform's answer to
	// OwnRepository: for a test that needs the other platform's.
	OwnRepositories func(isolation.Policy) bool

	// timings says whether this warden writes step timings (warden run
	// --timings-json, #192), once warden itself has answered
	// (timingsKnown); until then each run asks again.
	timingsMu    sync.Mutex
	timingsKnown bool
	timings      bool
}

// NewWarden builds a prover.
func NewWarden(r execx.Runner, wardenBin, noxBin string) *Warden {
	if wardenBin == "" {
		wardenBin = "warden"
	}
	if noxBin == "" {
		noxBin = "nox"
	}
	return &Warden{Runner: r, WardenBin: wardenBin, NoxBin: noxBin}
}

// Prove gates the commit. It returns nil only if the gate actually ran and
// actually passed.
func (w *Warden) Prove(ctx context.Context, req ports.ProveRequest) error {
	if strings.TrimSpace(req.SHA) == "" {
		return errors.New("prove: no commit")
	}

	// Check the toolchain before checking anything out. A missing binary is
	// certain to fail, and failing before the clone saves the operator a
	// worktree's worth of wait to learn it.
	if _, err := w.Runner.LookPath(w.WardenBin); err != nil {
		return fmt.Errorf("%w: %s is the source gate and kiln cannot pass a commit without it "+
			"(install warden or set KILN_WARDEN): %w", ports.ErrToolMissing, w.WardenBin, err)
	}
	if req.Nox {
		if _, err := w.Runner.LookPath(w.NoxBin); err != nil {
			return fmt.Errorf("%w: prove.nox is enabled but %s is not installed "+
				"(install nox, set KILN_NOX, or set prove.nox: false): %w", ports.ErrToolMissing, w.NoxBin, err)
		}
	}

	// A gate with secrets builds with caches of its own, made before its
	// first command and removed when it ends, failed or cancelled too
	// (#339). One the gate cannot have stops it: it never falls back to the
	// caches a run without secrets could have written.
	var caches *freshcache.Set
	if req.Policy.FreshCaches() {
		set, err := freshcache.ForRun(w.FreshDir)
		if err != nil {
			return fmt.Errorf("prove: the gate's own caches: %w", err)
		}
		// Not removed means left for worktree.Reap, not a verdict on the
		// commit: the gate's own result stands.
		defer func() { _ = set.Close() }()
		caches = set
	}

	phases := req.Phases
	if phases == nil {
		phases = &ports.ProvePhases{}
	}
	started := time.Now()
	var entered, left time.Time
	inTree := func(tree *worktree.Tree) error {
		dir := tree.Path
		entered = time.Now()
		phases.Checkout = entered.Sub(started)
		defer func() { left = time.Now() }()
		mark := time.Now()
		if err := materialize(req.RepoDir, dir, req.Materialize, req.Policy); err != nil {
			return err
		}
		if len(req.Materialize) > 0 {
			phases.Materialize = time.Since(mark)
		}
		if strings.TrimSpace(req.Setup) != "" {
			mark = time.Now()
			err := w.runSetup(ctx, req, tree, caches)
			phases.Setup = time.Since(mark)
			if err != nil {
				return err
			}
			if err := w.headIsTheCommit(ctx, req, tree, caches); err != nil {
				return err
			}
		}
		mark = time.Now()
		err := w.runGate(ctx, req, tree, phases, caches)
		phases.Warden = time.Since(mark)
		return err
	}
	var err error
	if w.OwnRepository(req.Policy) {
		// A confined run gets a repository of its own: its gate's git
		// registers worktrees there, never in the clone's .git (#345).
		err = worktree.WithPrivate(ctx, w.Runner, req.RepoDir, req.SHA, w.Filters, inTree)
	} else {
		err = worktree.WithTree(ctx, w.Runner, req.RepoDir, req.SHA, w.Filters, inTree)
	}
	if entered.IsZero() {
		// The checkout itself failed: all of it was the checkout.
		phases.Checkout = time.Since(started)
	} else {
		phases.Cleanup = time.Since(left)
	}
	return err
}

func (w *Warden) runGate(ctx context.Context, req ports.ProveRequest, tree *worktree.Tree, phases *ports.ProvePhases, caches *freshcache.Set) error {
	dir := tree.Path
	env := w.env(req, caches)
	confine := w.confinement(req, tree)
	args := gateArgs(req)
	timingsPath := ""
	if w.writesTimings(ctx) {
		// A directory of this run's own, outside the worktree: the only
		// path an untrusted gate is given beyond what it had (#192 review).
		timingsDir, err := os.MkdirTemp("", "kiln-timings-")
		if err == nil {
			defer func() { _ = os.RemoveAll(timingsDir) }()
			timingsPath = filepath.Join(timingsDir, "timings.json")
			args = append(args, "--timings-json", timingsPath)
			if confine != nil {
				confine.Writable = append(confine.Writable, timingsDir)
			}
		}
	}
	if !req.Policy.Skip {
		// An untrusted head (a fork's) is never signed with the box's key
		// (warden ADR 0010 §6). Tree reuse refuses a fork's proof only because
		// no verifier pins its signer, and warden signs with the key in its
		// config directory, so this gate gets a fresh, empty one: warden mints
		// a throwaway key there, and it is gone when the run is.
		keyDir, err := os.MkdirTemp("", "kiln-untrusted-warden-")
		if err != nil {
			return fmt.Errorf("prove: a throwaway warden key for an untrusted head: %w", err)
		}
		defer func() { _ = os.RemoveAll(keyDir) }()
		env = setVar(env, wardenConfigDir, keyDir)
		if confine != nil {
			confine.Writable = append(confine.Writable, keyDir)
		}
	}

	gateOut, gateTail := teeTail(req.Output)
	gateStarted := time.Now()
	gateStdout, gateStderr := &symptoms{}, &symptoms{}
	gateRes, err := w.Runner.Run(ctx, execx.Cmd{
		Name: w.WardenBin,
		// --attest-only is not optional, and it is not a tuning knob.
		//
		// `warden run pre-push` is a git hook implementation: it gates AND then
		// performs the push, fast-forwarding the branch to the checked tree.
		// Invoked bare from here it does two unacceptable things — it aborts
		// with "branch changed mid-run" because a detached worktree has no
		// branch to advance, and, worse, on a checkout that did have one it
		// would push from a build box.
		//
		// --attest-only is warden's CI mode, and its own documentation
		// describes this exact situation: run the full gate, write the
		// provenance note, move nothing. "A gate that pushed from CI would race
		// the next human push and fail on a stale ref."
		//
		// Kiln proves commits. It does not move refs.
		Args:    args,
		Dir:     dir,
		Env:     env,
		Stdout:  io.MultiWriter(gateOut, gateStdout),
		Stderr:  io.MultiWriter(gateOut, gateStderr),
		Confine: confine,
	})
	// Whatever the verdict: a failing gate's timings are the useful ones,
	// and reading them never changes the result.
	w.recordTimings(timingsPath, time.Since(gateStarted), req, phases, err)
	if phases != nil {
		// The kernel's figure, whatever the verdict: a gate that fails or is
		// killed for its memory is the one worth knowing about (#192).
		phases.PeakRSS, phases.PeakRSSUntrusted = gateRes.PeakRSS, !req.Policy.Secrets && gateRes.PeakRSS > 0
	}
	// A gate that passed but could not publish its note is still a passing
	// gate: its scanner runs, and a finding comes first.
	var unpublished error
	if err != nil {
		if _, killed := execx.KilledBy(err); killed {
			return fmt.Errorf("%w: %s", ports.ErrGateKilled, killedSummary(err))
		}
		code, isExit := execx.ExitCode(err)
		if !isExit {
			return fmt.Errorf("prove: %w", err)
		}
		if code == wardenEnvironment && strings.TrimSpace(req.Setup) == "" {
			return fmt.Errorf("%w: %w (kiln gates a fresh worktree, so dependencies the gate "+
				"needs are installed by prove.setup in .kiln.yaml, e.g. `setup: npm ci`)",
				ports.ErrToolMissing, err)
		}
		switch verdict := wardenVerdict(code); {
		case errors.Is(verdict, ports.ErrGateFailed):
			return markNoTimeout(blameHost(fmt.Errorf("%w: %w", verdict, reported(err, phases)), gateTail), gateStdout, gateStderr)
		case errors.Is(verdict, ports.ErrGatePassedUnpublished):
			unpublished = fmt.Errorf("%w: %w", verdict, err)
		default:
			return fmt.Errorf("%w: %w", verdict, err)
		}
	}

	if !req.Nox {
		return unpublished
	}

	// The scanner runs after the gate, not instead of it. Nox is a scanner
	// Kiln may invoke, not a second CI system: if `.warden.yaml` already runs
	// it as a step, this is redundant and `prove.nox: false` is the answer.
	// Its output is read like the gate's (#304): a finding is the commit's
	// under load, a scan whose advisory fetch timed out is not.
	noxStdout, noxStderr := &symptoms{}, &symptoms{}
	if _, err := w.Runner.Run(ctx, execx.Cmd{
		Name:    w.NoxBin,
		Args:    []string{"scan", "."},
		Dir:     dir,
		Env:     env,
		Stdout:  io.MultiWriter(orDiscard(req.Output), noxStdout),
		Stderr:  io.MultiWriter(orDiscard(req.Output), noxStderr),
		Confine: w.confinement(req, tree),
	}); err != nil {
		if _, isExit := execx.ExitCode(err); isExit {
			return markNoTimeout(fmt.Errorf("%w: nox scan reported findings: %w", ports.ErrGateFailed, err), noxStdout, noxStderr)
		}
		return fmt.Errorf("prove: nox scan: %w", err)
	}
	return unpublished
}

// runSetup runs prove.setup in the worktree.
//
// A failure is reported as the gate not having run, not as the commit failing
// it: an install that could not reach the registry has said nothing about the
// change, and telling its author otherwise is the misreport the exit-code
// split below exists to prevent.
func (w *Warden) runSetup(ctx context.Context, req ports.ProveRequest, tree *worktree.Tree, caches *freshcache.Set) error {
	if strings.TrimSpace(req.Setup) == "" {
		return nil
	}
	if _, err := w.Runner.Run(ctx, execx.Cmd{
		Name:    "sh",
		Args:    []string{"-c", req.Setup},
		Dir:     tree.Path,
		Env:     w.env(req, caches),
		Stdout:  req.Output,
		Stderr:  req.Output,
		Confine: w.confinement(req, tree),
	}); err != nil {
		return fmt.Errorf("%w: prove.setup failed: %w", ports.ErrToolMissing, err)
	}
	return nil
}

// headIsTheCommit refuses a run whose setup moved HEAD (#350 review). The
// gate names no commit: it gates HEAD, and a setup can move it (a git
// checkout in an install script). Asked by a git in the run's confinement,
// of the git directory the checkout found, so the tree's .git file is not
// read; a private tree's .git must still be a directory. Bounded, so a
// setup that left a pipe there holds up only its own run. The reason names
// the commit kiln checked out, never what git printed.
//
// It catches an accident, not an author: a pull request's author writes the
// gate's steps as well, so its verdict is never proof against its author.
func (w *Warden) headIsTheCommit(ctx context.Context, req ports.ProveRequest, tree *worktree.Tree, caches *freshcache.Set) error {
	refuse := func(what string) error {
		return fmt.Errorf("%w: %s after prove.setup: kiln gates only %s, the commit it checked out, "+
			"and a setup must leave HEAD there", ports.ErrGateFailed, what, req.SHA)
	}
	gitDir := tree.GitPrivate
	if gitDir == "" {
		gitDir = filepath.Join(tree.Path, ".git")
		if info, err := os.Lstat(gitDir); err != nil || !info.IsDir() {
			return refuse("the checkout's .git is no longer a directory")
		}
	}
	bounded, cancel := context.WithTimeout(ctx, headCheckTimeout)
	defer cancel()
	res, err := w.Runner.Run(bounded, execx.Cmd{
		Name: "git", Args: []string{"--git-dir=" + gitDir, "rev-parse", "--verify", "-q", "HEAD"},
		Dir: tree.Path, Env: w.env(req, caches), Confine: w.confinement(req, tree),
	})
	if err != nil {
		return headUnread(ctx, bounded, err, refuse)
	}
	if strings.TrimSuffix(res.Stdout, "\n") != req.SHA {
		return refuse("HEAD moved")
	}
	return nil
}

// headUnread says whose a failed read of HEAD is. A git that ran and
// refused is the commit's: its setup left HEAD unreadable. A run that was
// cancelled keeps its context's error; a git that ran out of time, was
// killed or never started is the machine's, as a failed setup is. Neither
// carries what git printed.
func headUnread(ctx, bounded context.Context, err error, refuse func(string) error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("prove: reading HEAD after prove.setup: %w", context.Cause(ctx))
	}
	_, killed := execx.KilledBy(err)
	if _, isExit := execx.ExitCode(err); isExit && !killed && bounded.Err() == nil {
		return refuse("kiln could not read HEAD")
	}
	why := "git did not start"
	switch {
	case bounded.Err() != nil:
		why = "git did not answer within " + headCheckTimeout.String()
	case killed:
		why = "git was killed"
	}
	return fmt.Errorf("%w: kiln could not read HEAD after prove.setup: %s; the machine's, not the commit's",
		ports.ErrToolMissing, why)
}

// headCheckTimeout bounds headIsTheCommit's git: a rev-parse.
const headCheckTimeout = time.Minute

// confinement keeps an untrusted run's commands off the operator's disk: the
// worktree and the untrusted Go cache are all they may write (#66 split 7).
// A trusted run gets nil; its commands need the operator's credentials.
//
// The tree's git directories come from its checkout, never from its .git,
// which the run writes: setup could point that anywhere.
func (w *Warden) confinement(req ports.ProveRequest, tree *worktree.Tree) *execx.Confinement {
	if !req.Policy.Confined() {
		return nil
	}
	c := &execx.Confinement{Root: tree.Path, GitCommon: tree.GitCommon, GitPrivate: tree.GitPrivate}
	if tree.SharedObjects != "" {
		// A private tree reads the clone's objects through its
		// alternates: granted read only (#345).
		c.Readable = []string{tree.SharedObjects}
	}
	if cache := gocache.UntrustedDir(w.GoCache); cache != "" {
		c.Writable = []string{cache}
	}
	return c
}

// OwnRepository says whether a run's gate gets a repository of its own
// (worktree.AddPrivate) rather than a worktree registered in the clone
// (#345). It is the one place this is decided: Prove checks the commit out
// by it, and the engine asks it whether to expect the gate's note
// (ports.OwnRepositories). No note is expected from a gate in a repository
// of its own (#350). Confined, it cannot read the box's warden key, so its
// note is signed by no key the box trusts. With KILN_CONFINE=off or on a
// kernel without Landlock nothing is confined: it may sign with that key
// and push its note itself, and kiln still takes nothing from that
// repository.
func (w *Warden) OwnRepository(p isolation.Policy) bool {
	if w.OwnRepositories != nil {
		return w.OwnRepositories(p)
	}
	return privateTree(p)
}

// privateTree is OwnRepository's answer on this platform: on Linux, where
// Landlock keeps the clone's .git read-only for a confined run and a gate's
// git could not register a worktree there. macOS keeps the registered
// worktree, and its gate signs with the box's key, until ADR 0020 decides
// its path.
var privateTree = func(p isolation.Policy) bool { return runtime.GOOS == "linux" && p.Confined() }

// env builds the child environment.
//
// A run permitted to hold secrets inherits the operator's environment
// unchanged (nil means inherit) — Warden needs its signing key, and the build
// steps a repository configures may legitimately need credentials.
//
// A run *not* permitted to hold secrets gets a scrubbed copy. This is the
// concrete meaning of the fork row in the isolation matrix: the code about to
// execute was authored by whoever opened the pull request, so the environment
// it executes in must not contain a registry password to steal.
//
// Both paths get kiln's GOCACHE when there is one. It is a path, not a
// credential, and a fork build left on the operator's cache would grow it
// exactly as every build did before kiln had a cache of its own.
//
// A gate with secrets builds with the run's own caches (caches, #339) in
// place of the box's.
func (w *Warden) env(req ports.ProveRequest, caches *freshcache.Set) []string {
	if caches == nil && req.Policy.Secrets && len(req.ServiceEnv) == 0 && w.GoCache == "" {
		return nil
	}
	// Non-nil replaces the whole environment, so an inherited one has to be
	// rebuilt explicitly once there is anything to add to it. Service
	// addresses are not secrets — they are ephemeral loopback ports on this
	// box — and a fork's tests need the database as much as anyone's.
	env := w.GateEnviron(req.Policy)
	if caches != nil {
		env = caches.Env(env)
	}
	return append(env, req.ServiceEnv...)
}

// GateEnviron is the environment a gate runs with under policy, before the
// run's service addresses are added. The runner identity of a tree-scoped
// proof hashes exactly this (#191), so it must stay the one source of it.
func (w *Warden) GateEnviron(policy isolation.Policy) []string {
	if policy.Secrets {
		return gocache.Env(os.Environ(), w.GoCache)
	}
	// Its own cache: a gate without secrets must not write what a signed
	// build will later read (#142).
	return append(gocache.Env(execx.Scrub(os.Environ()), gocache.UntrustedDir(w.GoCache)),
		// Mark the isolation so a repo's own checks can behave accordingly —
		// skipping an integration test that needs a credential, say — instead
		// of failing confusingly on a variable that is not there.
		"KILN_ISOLATED=1",
	)
}

// RunnerEnviron is GateEnviron as the gate's process receives it, after the
// hardening every subprocess gets (execx.ChildEnv): no inherited KUBECONFIG,
// kiln's git configuration. The runner identity of a tree-scoped proof hashes
// this (#191), so it describes what the gate really runs with.
//
// A gate with fresh caches gets a new directory each run, so the identity
// names their place by freshRunCaches: that they are the run's own counts,
// not where they were made.
func (w *Warden) RunnerEnviron(policy isolation.Policy) []string {
	env := w.GateEnviron(policy)
	if policy.FreshCaches() {
		env = (&freshcache.Set{Root: freshRunCaches, GoBuild: freshcache.GoBuildFresh}).Env(env)
	}
	return execx.ChildEnv(env)
}

// freshRunCaches stands for a run's own caches in its runner identity.
const freshRunCaches = "<the run's own caches>"

// gateArgs is the warden invocation. A trusted head asked for a tree-scoped
// proof records one bound to the runner identity (warden ADR 0010); an
// untrusted head never does, whatever the request says.
func gateArgs(req ports.ProveRequest) []string {
	args := []string{"run", "pre-push", "--attest-only"}
	if req.TreeRunner != "" && req.Policy.Skip {
		args = append(args, "--proof-key", "tree", "--runner", req.TreeRunner)
	}
	return args
}

// wardenConfigDir is where warden keeps its signing key.
const wardenConfigDir = "WARDEN_CONFIG_DIR"

// setVar replaces name in env, which must be an explicit environment.
func setVar(env []string, name, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if n, _, _ := strings.Cut(kv, "="); n != name {
			out = append(out, kv)
		}
	}
	return append(out, name+"="+value)
}

// Warden's exit codes follow sysexits(3), and the distinction is the whole
// point of them: 75 and 78 both mean the gate never ran, which is not the
// claim that a gate rejection makes. Collapsing all three into one failure
// told an author their commit was bad when nothing had looked at it — a real
// box posted exactly that on a healthy main.
const (
	wardenUnpublished = 4  // the gate passed; its note was not published (warden >= 0.33.1)
	wardenContention  = 75 // EX_TEMPFAIL: a machine-global lock was held
	wardenEnvironment = 78 // EX_CONFIG: a step's toolchain is not installed
)

// wardenVerdict says what a warden exit code actually claims.
//
// Anything unrecognised is a gate failure, which is the safe direction: an
// exit code kiln has not been taught about must not excuse a commit.
func wardenVerdict(code int) error {
	switch code {
	case wardenUnpublished:
		return ports.ErrGatePassedUnpublished
	case wardenContention:
		return ports.ErrGateUnavailable
	case wardenEnvironment:
		return ports.ErrToolMissing
	default:
		return ports.ErrGateFailed
	}
}

// writesTimings says whether this warden takes --timings-json (warden
// v0.49.0): asked once, by the argument check warden makes before it does
// anything else, for either hook, in a directory with no repository. The
// pre-commit hook, so the probe is never mistaken for the gate.
//
// Only warden's own answer is kept: exit 2 with its usage line, which names
// the flag, or its "unknown argument" refusal. A probe that could not start,
// was cancelled or said anything else is asked again on the next run, so one
// bad moment does not turn timings off for the life of the process (#331
// review); that run records none.
func (w *Warden) writesTimings(ctx context.Context) bool {
	w.timingsMu.Lock()
	defer w.timingsMu.Unlock()
	if w.timingsKnown {
		return w.timings
	}
	res, err := w.Runner.Run(ctx, execx.Cmd{
		Name: w.WardenBin, Args: []string{"run", "pre-commit", "--timings-json"}, Dir: os.TempDir(),
	})
	said := res.Stdout + res.Stderr
	if code, isExit := execx.ExitCode(err); !isExit || code != 2 || ctx.Err() != nil {
		return false
	}
	switch {
	case strings.Contains(said, "[--timings-json PATH]"):
		w.timingsKnown, w.timings = true, true
	case strings.Contains(said, `unknown argument "--timings-json"`):
		w.timingsKnown, w.timings = true, false
	}
	return w.timings
}

// recordTimings reads the gate's timings into phases. It has no result to
// give: timings never change the gate's.
func (w *Warden) recordTimings(path string, took time.Duration, req ports.ProveRequest, phases *ports.ProvePhases, runErr error) {
	if path == "" || phases == nil {
		return
	}
	got := readTimings(path, took)
	phases.Steps, phases.Batches, phases.StepsDropped = got.Steps, got.Batches, got.Dropped
	phases.StepsUntrusted = !req.Policy.Secrets
	phases.StepsGate = gateVerdictOf(runErr)
}

// gateVerdictOf is what warden's run said of the gate, by its exit (#331
// review): passed (0, or 4, a pass whose note was not published), failed
// (a gate rejection), or inconclusive (the gate never reached a verdict: a
// held lock, a missing tool, a run that could not start, was cancelled or
// timed out).
func gateVerdictOf(err error) string {
	if err == nil {
		return "passed"
	}
	if _, killed := execx.KilledBy(err); killed {
		return "inconclusive"
	}
	code, isExit := execx.ExitCode(err)
	if !isExit {
		return "inconclusive"
	}
	switch v := wardenVerdict(code); {
	case errors.Is(v, ports.ErrGatePassedUnpublished):
		return "passed"
	case errors.Is(v, ports.ErrGateFailed):
		return "failed"
	}
	return "inconclusive"
}

// killedSummary is how a killed warden is reported: the command and the
// signal, never what it printed (#307).
func killedSummary(err error) string {
	var ee *execx.ExitError
	if errors.As(err, &ee) {
		return ee.Summary()
	}
	return "killed by a signal"
}
