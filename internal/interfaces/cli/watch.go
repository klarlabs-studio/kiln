package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/poll"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/application/watch"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcli"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/gocache"
	"go.klarlabs.de/kiln/internal/infrastructure/health"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
	"go.klarlabs.de/kiln/internal/infrastructure/logrotate"
	"go.klarlabs.de/kiln/internal/infrastructure/prune"
	"go.klarlabs.de/kiln/internal/infrastructure/schedule"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// runWatch backs both `kiln watch` and `kiln poll`.
//
// One implementation, one flag. Two commands that discover work in two
// slightly different ways would be two chances to get the fork rules wrong,
// so poll is watch with the untrusted half switched off.
func runWatch(ctx context.Context, args []string, io IO, branchesOnly bool) error {
	name := "watch"
	if branchesOnly {
		name = "poll"
	}

	fs := newFlagSet(name, io)
	repos := fs.String("repos", "", "comma-separated repositories to watch, or a glob like /srv/*")
	once := fs.Bool("once", false, "run a single tick and exit (this is the cron shape)")
	every := fs.String("every", "", "loop with this interval, e.g. 1m")
	dryRun := fs.Bool("dry-run", false, "print the jobs a tick would run, and run none of them")
	dir := fs.String("dir", "", "repository directory")
	pipelinePath := fs.String("pipeline", "", "pipeline file (default <dir>/.kiln.yaml)")
	quiet := fs.Bool("quiet", false, "do not stream subprocess output")
	if err := fs.Parse(args); err != nil {
		return wrapExit(ExitUsage, err)
	}
	if *once && *every != "" {
		return failWith(ExitUsage, "--once and --every are mutually exclusive")
	}
	if *repos != "" && *dir != "" {
		return failWith(ExitUsage, "--repos and --dir are mutually exclusive")
	}

	if *repos != "" {
		dirs, err := expandRepos(*repos)
		if err != nil {
			return wrapExit(ExitUsage, err)
		}
		return watchMany(ctx, io, dirs, watchOptions{
			name: name, branchesOnly: branchesOnly, pipelinePath: *pipelinePath,
			every: *every, dryRun: *dryRun, quiet: *quiet,
		})
	}

	deps, err := bootWatch(ctx, io, boot.Options{
		Dir:          *dir,
		PipelinePath: *pipelinePath,
		Output:       quietOr(*quiet, os.Stderr),
	}, branchesOnly, *dryRun)
	if err != nil {
		return wrapExit(ExitConfig, err)
	}

	watcher := newWatcher(deps, branchesOnly)

	if *every != "" {
		interval, err := parseInterval(*every)
		if err != nil {
			return wrapExit(ExitUsage, err)
		}
		// Every returns nil on cancellation: Ctrl-C is how an operator stops a
		// watcher, not a failure.
		//
		// The lock is taken per tick rather than for the whole loop, so a
		// long-lived `--every` watcher does not shut out a one-off `kiln run`
		// between its ticks.
		return watcher.Every(ctx, interval, *dryRun)
	}

	// Default to a single tick. `kiln watch` with no flags is the cron entry,
	// and a command that unexpectedly never returned would be a nasty surprise
	// in a crontab.
	//
	// A dry run takes no lock: it writes nothing and builds nothing, and
	// refusing to show an operator the plan because a build is in flight would
	// be obstructive at exactly the wrong moment.
	if *dryRun {
		return finishTick(ctx, watcher, io, branchesOnly, true)
	}

	return withRepoLock(deps.Dir, "kiln "+name,
		func(h fmt.Stringer) error {
			// Overlap is expected under cron and is not a fault. Exiting
			// non-zero here would page somebody every time a build outran the
			// schedule.
			io.printf("busy   %s is already working here (%s)\n", name, h)
			return nil
		},
		func() error { return finishTick(ctx, watcher, io, branchesOnly, false) })
}

// watchOptions carries the flags shared by every repository in a fleet tick.
type watchOptions struct {
	name         string
	branchesOnly bool
	pipelinePath string
	every        string
	dryRun       bool
	quiet        bool
}

// expandRepos turns --repos into directories.
//
// Accepts both a comma-separated list and a glob, because an operator with
// /srv/{a,b,c} should not have to name them and an operator with three
// unrelated paths should not have to invent a common parent.
func expandRepos(spec string) ([]string, error) {
	seen := map[string]bool{}
	var dirs []string

	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		matches := []string{part}
		if strings.ContainsAny(part, "*?[") {
			var err error
			if matches, err = filepath.Glob(part); err != nil {
				return nil, fmt.Errorf("--repos %q: %w", part, err)
			}
			sort.Strings(matches)
		}
		for _, m := range matches {
			abs, err := filepath.Abs(m)
			if err != nil {
				return nil, fmt.Errorf("--repos %q: %w", m, err)
			}
			if info, err := os.Stat(abs); err != nil || !info.IsDir() {
				// A glob that matched a file is a typo, not a repository.
				continue
			}
			if !seen[abs] {
				seen[abs] = true
				dirs = append(dirs, abs)
			}
		}
	}

	if len(dirs) == 0 {
		return nil, fmt.Errorf("--repos %q matched no directories", spec)
	}
	return dirs, nil
}

// watchMany ticks a fleet from one process.
//
// Sequential rather than concurrent, deliberately. The expensive parts of a
// tick — docker build, a cross-compile, the gate's test suite — already
// saturate a build box, so running four at once makes all four slower and the
// output impossible to read. The repository lock also means a parallel fleet
// would mostly be waiting on itself wherever two entries share a checkout.
//
// One repository failing never stops the others: that is the whole reason to
// run a fleet from one process rather than accept a single point of failure.
func watchMany(ctx context.Context, io IO, dirs []string, opts watchOptions) error {
	if opts.every != "" {
		interval, err := parseInterval(opts.every)
		if err != nil {
			return wrapExit(ExitUsage, err)
		}
		return fleetLoop(ctx, io, dirs, opts, interval)
	}
	return fleetTick(ctx, io, dirs, opts)
}

func fleetLoop(ctx context.Context, io IO, dirs []string, opts watchOptions, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		// A failing tick is logged by fleetTick and does not end the loop, for
		// the same reason a single watcher's does not: an unattended process
		// that exits on the first bad minute is worse than one that retries.
		_ = fleetTick(ctx, io, dirs, opts)

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func fleetTick(ctx context.Context, io IO, dirs []string, opts watchOptions) error {
	failed := 0
	for _, dir := range dirs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		io.printf("== %s\n", dir)

		if err := watchOne(ctx, io, dir, opts); err != nil {
			failed++
			io.printf("   %v\n", err)
		}
	}
	if failed > 0 {
		return failWith(ExitFailed, "%d of %d repositories failed", failed, len(dirs))
	}
	return nil
}

// watchOne runs a single repository's tick with its own pipeline, ledger and
// lock. Booting per repository rather than reusing one graph is the point:
// two repositories share nothing but the binary.
func watchOne(ctx context.Context, io IO, dir string, opts watchOptions) error {
	deps, err := bootWatch(ctx, io, boot.Options{
		Dir:          dir,
		PipelinePath: opts.pipelinePath,
		Output:       quietOr(opts.quiet, os.Stderr),
		// Each repository's remote comes from its own KILN_REMOTE_URLS
		// entry, never from one URL for all of them (#220).
		Fleet: true,
	}, opts.branchesOnly, opts.dryRun)
	if err != nil {
		return err
	}

	watcher := newWatcher(deps, opts.branchesOnly)
	if interval, err := parseInterval(opts.every); opts.every != "" && err == nil {
		watcher.TickEvery = interval
	}

	if opts.dryRun {
		return finishTick(ctx, watcher, io, opts.branchesOnly, true)
	}
	return withRepoLock(deps.Dir, "kiln "+opts.name,
		func(h fmt.Stringer) error {
			io.printf("   busy: already working here (%s)\n", h)
			return nil
		},
		func() error { return finishTick(ctx, watcher, io, opts.branchesOnly, false) })
}

// newWatcher builds a watcher from the assembled graph, so the single-repo and
// fleet paths cannot drift in what they wire.
func newWatcher(deps *boot.Deps, branchesOnly bool) *watch.Watcher {
	w := &watch.Watcher{
		Engine:       deps.Engine,
		Store:        deps.Store,
		Git:          &gitcli.Git{Runner: deps.GitRunner, Remote: deps.Remote},
		Forge:        deps.GitHub,
		Log:          deps.Log,
		Output:       deps.Output(),
		Dir:          deps.Dir,
		Pipeline:     deps.Pipeline,
		Repo:         repoName(deps),
		BranchesOnly: branchesOnly,
		// Beside the ledger, in the directory kiln already owns, so a
		// repository gains no new top-level clutter and the interval survives
		// a restart.
		Schedule:         schedule.NewStore(filepath.Dir(deps.Store.Path())),
		Worktrees:        &worktree.Trees{Runner: deps.Runner, Filters: deps.Checkout},
		Locks:            lock.NewLocks(),
		Pruner:           prune.New(deps.Runner, deps.Log),
		BuildCacheMaxAge: deps.Env.BuildCacheMaxAge,
		// Derived from the repository, not passed in by the unit: every box
		// ever installed already runs in the repository and writes to this
		// path, so rotation reaches them all on upgrade, with no reinstall.
		// Outside a box the file does not exist and rotation does nothing.
		Logs:       logrotate.New(boxLogPath(deps.Dir)),
		GoCache:    goCacheTrimmer(deps),
		Admission:  admissionGate(deps),
		TickEvery:  deps.Env.TickEvery,
		Health:     health.New(deps.Runner),
		MinFree:    deps.Env.MinFree,
		PlanImages: deps.Dry(),
	}
	// Red pull request heads rerun only when no other build waits (#412):
	// the machine's queue, the same one admission waits in.
	w.RerunRedWhenIdle = deps.Env.RerunRedWhenIdle()
	if look, ok := w.Admission.Queue.(ports.QueueLook); ok {
		w.Line = look
	}
	// One rerun because the tools changed at a time across the boxes (#414).
	w.ToolsTurn = deps.ToolsRerunTurn()
	// The operator's retry requests (kiln retry, ADR 0018).
	retries, err := boxRetries(deps.Env, filepath.Dir(deps.Store.Path()), func(msg string, args ...any) {
		deps.Log.Info(msg, args...)
	})
	if err != nil {
		deps.Log.Warn("not reading retry requests", "err", err)
	} else if retries != nil {
		w.Retries = retries
	}
	return w
}

// goCacheTrimmer trims the cache boot claimed, and nothing else: an empty
// deps.Env.GoCache means the operator set GOCACHE, turned kiln's cache off,
// or boot could not claim one, and in every one of those cases the directory
// is not kiln's to delete from. Returning the interface's nil explicitly
// rather than a nil *Trimmer is what makes the watcher's nil check work.
func goCacheTrimmer(deps *boot.Deps) ports.CacheTrimmer {
	if deps.Env.GoCache == "" {
		return nil
	}
	t := gocache.NewTrimmer(deps.Env.GoCache, deps.Env.GoCacheMaxSize)
	t.TotalMaxSize, t.MinFree, t.FreeSpace = deps.Env.GoCacheTotalMaxSize, deps.Env.GoCacheMinFree, gocache.FreeSpace
	return t
}

func finishTick(ctx context.Context, w *watch.Watcher, io IO, branchesOnly, dryRun bool) error {
	result, err := tick(ctx, w, branchesOnly, dryRun)
	if errors.Is(err, ports.ErrBoxNotReady) {
		// Not a build failure and not a broken watcher: the machine needs
		// attention, and no commit is blamed for it.
		return wrapExit(ExitNotReady, err)
	}
	if err != nil {
		return wrapExit(ExitError, err)
	}
	printTick(io, result, dryRun)

	if n := result.Failures(); n > 0 {
		// The tick itself worked; some jobs did not. Cron should see this as a
		// build failure, not as a broken watcher.
		return failWith(ExitFailed, "%d job(s) failed", n)
	}
	return nil
}

func tick(ctx context.Context, w *watch.Watcher, branchesOnly, dryRun bool) (watch.Result, error) {
	if branchesOnly {
		return poll.New(w).Once(ctx, dryRun)
	}
	return w.Once(ctx, dryRun)
}

func printTick(io IO, res watch.Result, dryRun bool) {
	if len(res.Discovered) == 0 {
		io.print("nothing to build\n")
		return
	}

	for _, job := range res.Skipped {
		io.printf("skip    %-24s %s (already built)\n", job.Label, run.ShortSHA(job.SHA))
	}
	for _, wait := range res.Waiting {
		if wait.Stopped {
			io.printf("stop    %-24s %s (inconclusive %d times: the gate oversubscribes the machine by itself; "+
				"cap its parallelism and push, or kiln run --ref %s; %s)\n",
				wait.Job.Label, run.ShortSHA(wait.Job.SHA), engine.SelfOversubscribedLimit, wait.Job.Ref,
				engine.DescribeBackoff(wait.Retry))
			continue
		}
		if wait.Idle {
			io.printf("wait    %-24s %s (red, unchanged: runs again once no other build waits for the machine)\n",
				wait.Job.Label, run.ShortSHA(wait.Job.SHA))
			continue
		}
		why := "failed recently"
		switch {
		case wait.Settled:
			why = "failed on this commit, waiting for a change"
		case wait.Exhausted:
			why = fmt.Sprintf("failed %d times in a row for the box's reasons; retrying daily", engine.EnvironmentRetryLimit)
		}
		io.printf("wait    %-24s %s (%s; %s)\n", wait.Job.Label, run.ShortSHA(wait.Job.SHA),
			why, engine.DescribeBackoff(wait.Retry))
	}
	for _, outcome := range res.Executed {
		job := outcome.Job
		switch {
		case dryRun:
			io.printf("plan    %-24s %s %s\n", job.Label, run.ShortSHA(job.SHA), job.Event)
		case outcome.Err != nil:
			io.printf("FAIL    %-24s %s: %v\n", job.Label, run.ShortSHA(job.SHA), outcome.Err)
		case outcome.Run != nil && outcome.Run.ProvenBy != "":
			io.printf("reused  %-24s %s (the proof of %s covers this tree; no gate ran)\n",
				job.Label, run.ShortSHA(job.SHA), run.ShortSHA(outcome.Run.ProvenBy))
		case outcome.Run != nil && outcome.Run.Republished:
			io.printf("publish %-24s %s (the proof of an earlier passing gate is on the remote now; no gate ran)\n",
				job.Label, run.ShortSHA(job.SHA))
		default:
			io.printf("built   %-24s %s%s\n", job.Label, run.ShortSHA(job.SHA), digestSuffix(outcome))
		}
	}
	queued := make(map[string]int, len(res.Queued))
	for _, q := range res.Queued {
		queued[q.Job.Ref] = q.Place
	}
	for _, job := range res.Deferred {
		if place, ok := queued[job.Ref]; ok {
			io.printf("queued  %-24s %s (deferred with its place in line kept, %d ahead; next tick)\n",
				job.Label, run.ShortSHA(job.SHA), place)
			continue
		}
		io.printf("defer   %-24s %s (the box cannot run it now; next tick)\n", job.Label, run.ShortSHA(job.SHA))
	}
	for _, job := range res.Superseded {
		io.printf("skip    %-24s %s (superseded by a newer revision of its ref while it waited)\n",
			job.Label, run.ShortSHA(job.SHA))
	}
}

func digestSuffix(o watch.Outcome) string {
	if o.Run == nil || o.Run.Digest == "" {
		return ""
	}
	return " → " + o.Run.Digest
}

// The box's GitHub client must answer fork approval, or every fork waits
// forever under the default watch.forks: approved (ADR 0006).
var _ watch.ForkApprover = (*github.Client)(nil)

// bootWatch boots a watch tick. A boot a guard refuses still says so where
// people look (#351): on the forge, on the commits this tick would have
// built, and in the box's record for kiln box list and doctor. The tick
// then fails as before. A dry run writes nothing, so it tells nobody.
//
// The telling takes the repository's lock, as a tick's build does: two
// ticks at once would tell twice. When another holds it, the telling is
// left to that one.
func bootWatch(ctx context.Context, io IO, opts boot.Options, branchesOnly, dryRun bool) (*boot.Deps, error) {
	opts.ReadOnly = dryRun
	deps, err := boot.Build(ctx, opts)
	if err == nil {
		return deps, nil
	}
	refusal, ok := ports.RefusalOf(err)
	if !ok || dryRun {
		return nil, err
	}
	io.printf("refused  this box refuses to build: %s; %s\n", refusal.Reason, refusal.Clear)
	dir, derr := boot.BoxDir(opts)
	if derr != nil {
		return nil, err
	}
	_ = withRepoLock(dir, "kiln watch (telling a refusal)",
		func(fmt.Stringer) error { return nil },
		func() error {
			if rerr := boot.ReportRefusal(ctx, opts, branchesOnly, err); rerr != nil {
				io.printf("refused  not every commit was told: %v\n", rerr)
			}
			return nil
		})
	return nil, err
}
