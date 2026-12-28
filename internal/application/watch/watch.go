// Package watch is unattended discovery.
//
// Kiln is daemon-less by default. There is no webhook to receive, no runner to
// register and nothing to keep alive: a cron entry runs `kiln watch --once`,
// which fetches, works out what is new, builds it, and exits. `--every` is the
// same tick in a loop, for an operator who would rather run a process than a
// crontab.
//
// Idempotence is what makes that safe. Every tick recomputes the whole set of
// interesting refs from scratch and drops the ones a successful run already
// covers, so a missed tick self-heals and a doubled tick is a no-op.
package watch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"

	"go.klarlabs.de/fortify/retry"

	"go.klarlabs.de/kiln/internal/application/admission"
	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/forge"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// PRRefNamespace is where pull request heads are parked locally. A private
// namespace rather than a branch: these are other people's commits, and they
// must never be mistaken for something this checkout is tracking.
const PRRefNamespace = "refs/kiln/pr/"

// Job is one unit of discovered work.
type Job struct {
	SHA   string
	Ref   string
	Event isolation.Event
	Fork  bool
	// Label is a short human name for the log and `--dry-run` output.
	Label string
}

// Forge is the part of the GitHub client discovery needs: which pull requests
// are open, and which of those come from a fork.
//
// Nil, or Enabled reporting false, means the question cannot be asked. That is
// not the same as "none are open", and the difference decides whether a pull
// ref that is missing from the answer is known-closed or merely unknown — see
// pullDecision.
type Forge interface {
	Enabled() bool
	ListOpenPulls(ctx context.Context) ([]forge.Pull, error)
}

// ForkApprover answers whether a maintainer approved a fork pull request's
// exact head. A Forge that does not implement it cannot admit forks under
// watch.forks: approved (ADR 0006).
type ForkApprover interface {
	ForkApproved(ctx context.Context, number int, sha string) (bool, error)
}

// Watcher discovers and executes work.
type Watcher struct {
	// HeadCheck is how often a running pull request job asks the remote
	// whether its head moved on (#245). Zero uses DefaultHeadCheck.
	HeadCheck time.Duration
	Engine    *engine.Engine
	Store     ports.Ledger
	// Forge answers which pull requests are open. An interface rather than
	// *github.Client because that is the whole question this package asks of
	// GitHub, and because a concrete client cannot be substituted in a test —
	// which is why the closed-pull-request logic had to be extracted as a pure
	// function to be testable at all. ports.PullProposer is the same idea.
	Forge Forge
	Log   ports.Logger
	// Output receives the subprocess output of every run a tick starts —
	// warden's step results, the image build. Nil keeps them quiet. On an
	// unattended box it is the only record of why a gate failed, so a
	// surface that has somewhere to write must set it.
	Output io.Writer

	// Dir is the repository to watch.
	Dir string
	// Pipeline supplies the watch configuration and the event routing.
	Pipeline config.Pipeline
	// Repo is owner/name for the ledger.
	Repo string
	// Retries are the operator's requests to run a commit again now (kiln
	// retry, ADR 0018). Nil reads none.
	Retries ports.RetryRequests
	// BranchesOnly restricts discovery to the tracked branch. `kiln poll` sets
	// it; it is the subset of watch that needs no GitHub token at all.
	BranchesOnly bool
	// FetchAttempts bounds the per-fetch retry. Zero uses the default.
	FetchAttempts int
	// Schedule remembers when each scheduled task last fired. Nil disables
	// scheduled tasks, which is what a caller with no persistent directory —
	// a test, a dry run — should get.
	Schedule ports.Schedule
	// Now is the clock, injectable so a test can state what "tomorrow" means
	// rather than sleep through it.
	Now func() time.Time
	// Git answers the questions discovery asks of the repository. The
	// application never names a git command: which format string produces a
	// peeled annotated tag is not a decision it makes.
	Git ports.Git
	// Locks serialises this repository against another kiln — a box ticking
	// while an operator runs one by hand in the same checkout.
	Locks ports.Locks
	// Worktrees reaps checkouts a dying process left behind. Nil disables the
	// sweep, which is what a caller with no repository — a test — should get.
	Worktrees ports.Worktrees
	// Pruner reclaims docker disk each tick. Nil disables it.
	Pruner ports.Pruner
	// BuildCacheMaxAge is passed through to the pruner.
	BuildCacheMaxAge time.Duration
	// Logs rotates the box log each tick. Nil disables it.
	Logs ports.LogRotator
	// GoCache trims the Go build cache kiln's builds use, each tick. Nil
	// disables it — kiln manages no cache when the operator set GOCACHE or
	// KILN_GOCACHE=off.
	GoCache ports.CacheTrimmer
	// Admission decides when each build may start: its place in the
	// machine's queue, the machine's load and a build slot. The same gate
	// `kiln run` asks, so a build started by hand and a box's tick wait in
	// one line. The zero Gate admits every build at once, which is what a
	// test that is not about admission should get.
	Admission admission.Gate
	// RerunRedWhenIdle holds an automatic rerun of a red pull request head
	// until no other build waits for the machine (#412, KILN_RERUN_RED=idle).
	RerunRedWhenIdle bool
	// Line is the machine's queue as RerunRedWhenIdle, and a tools rerun,
	// ask it.
	Line ports.QueueLook
	// ToolsTurn is the turn a rerun only because kiln's tools changed takes
	// before it builds, shared by every box on the machine (#414): one such
	// rerun at a time. Nil limits nothing across boxes.
	ToolsTurn ToolsTurn
	// TickEvery is how often this box ticks, when it knows: the interval of
	// `kiln watch --every`, or KILN_TICK_EVERY, which `kiln box install`
	// writes into the schedule. A job deferred to the next tick says when
	// that is due, so the box that just built waits for it until then (#217).
	// Zero says nothing, and the queue falls back to its grace.
	TickEvery time.Duration
	// tickStarted is when the current tick began.
	tickStarted time.Time
	// Health answers whether the box can build at all. Nil skips the checks,
	// which is what a test that is not about them should get.
	Health ports.BoxHealth
	// MinFree is the free space below which a tick builds nothing. Zero
	// disables the disk check.
	MinFree uint64
	// PlanImages mirrors KILN_DRY: images are planned rather than built, so
	// they need no docker daemon.
	PlanImages bool
}

// Result summarises one tick.
type Result struct {
	// Discovered is every job the tick found, before filtering.
	Discovered []Job
	// Skipped are the jobs a successful run already covers.
	Skipped []Job
	// Waiting are the jobs whose last run failed and that are not due for
	// another attempt yet. Kept apart from Skipped because "already built"
	// and "failed, retrying later" call for different things from whoever
	// reads the tick — and a box that printed the first for the second hid a
	// stalled pull request for two days (#79).
	Waiting []Wait
	// Executed are the jobs that ran, with their outcomes.
	Executed []Outcome
	// Deferred are the jobs left for the next tick because the box could not
	// run them now: every machine build slot was taken, or they need docker
	// and the daemon is not answering. They are not failures and nothing is
	// recorded against them, so a later tick builds them.
	Deferred []Job
	// Queued are the deferred jobs that kept a place in the machine's line
	// (#180): the next tick that asks for them takes up the same place
	// rather than joining at the back. A subset of Deferred.
	Queued []Queued
	// Superseded are the jobs a newer revision of the same ref took the
	// place of while they waited. Not built and not recorded: only the
	// current head of a ref is worth a slot.
	Superseded []Job
	// Busy says the machine had no slot, or too high a load, for a job this
	// tick. A job deferred because docker is not answering does not make it
	// busy: that says nothing about the machine's slots (#250 review).
	Busy bool `json:"-"`
}

// Queued is a deferred job holding a place in the machine's line.
type Queued struct {
	Job Job
	// Place is how many places in line are ahead of it, waiting or not.
	Place int
}

// Wait is a job held back by the retry backoff.
type Wait struct {
	Job Job
	// Retry is how long until the job is due again.
	Retry time.Duration
	// Settled means the commit failed on its own merits and waits for its
	// inputs to change; otherwise it is the ordinary backoff.
	Settled bool
	// Stopped means the gate oversubscribed the machine by itself too often
	// for this commit, and the loop retries it only once a day (#211). A new
	// commit, new inputs or `kiln run` moves it sooner.
	Stopped bool
	// Exhausted means the commit failed engine.EnvironmentRetryLimit times
	// in a row for the box's reasons, and the loop retries it daily.
	Exhausted bool
	// Idle means a red pull request head waits to be rerun until no other
	// build waits for the machine (#412).
	Idle bool
}

// Outcome pairs a job with what happened to it.
type Outcome struct {
	Job Job
	Run *run.Run
	Err error
}

// Failures counts the jobs that failed.
func (r Result) Failures() int {
	n := 0
	for _, o := range r.Executed {
		if o.Err != nil {
			n++
		}
	}
	return n
}

// Once performs a single tick: fetch, discover, filter, execute.
//
// One job's failure does not abort the tick. A broken pull request must not
// stop main from building — that would let anybody with push access to a fork
// halt the pipeline by opening a PR that fails to check out.
func (w *Watcher) Once(ctx context.Context, dryRun bool) (Result, error) {
	w.tickStarted = w.now()
	if !dryRun {
		w.rotateLog(ctx)
		w.reap(ctx)
		w.prune(ctx)
		w.trimGoCache(ctx)
		// After the housekeeping, which is what frees the space.
		if err := w.checkDisk(); err != nil {
			return Result{}, err
		}
	}

	// Before the fetch, because the answer decides what to fetch; once, because
	// the same answer then decides fork-ness and closed-ness in discovery.
	pulls := w.askForge(ctx)

	if err := w.fetch(ctx, pulls); err != nil {
		return Result{}, err
	}

	// After the fetch, so every commit it names is here; once, because the
	// tick holds the repository lock while it waits (#220).
	remote, err := w.askRemote(ctx)
	if err != nil {
		return Result{}, err
	}

	jobs, err := w.discover(ctx, remote, pulls)
	if err != nil {
		return Result{}, err
	}
	w.sayWaitingTags(remote, dryRun)

	all := jobs
	jobs, base, err := w.applyBaseline(ctx, jobs, remote, pulls.authoritative, dryRun)
	if err != nil {
		return Result{}, err
	}
	jobs = w.dropSuperseded(jobs, all, base)

	result, err := w.runJobs(ctx, jobs, dryRun)
	switch {
	case dryRun, w.BranchesOnly, err != nil:
		// A poll of the branch alone discovered no pull request, and a tick
		// that failed did not get to every one: the last list stays as the
		// last tick that looked at them all left it.
	case w.RerunRedWhenIdle && w.Pipeline.WatchPullRequests():
		w.sayWaitingReruns(result)
	default:
		// Switched off, or a plan that watches no pull request: nothing is
		// held, and the last list must not go on telling kiln status that
		// a rerun waits.
		w.forgetWaitingReruns()
	}
	// After the jobs, against the head this tick fetched: discovery and the
	// tick's builds never wait behind a scheduled task, which waits in the
	// machine's line like them (#196).
	if !dryRun && err == nil {
		w.runScheduled(ctx, remote, result.Busy)
	}
	return result, err
}

// runJobs filters the discovered jobs against the ledger and builds the rest,
// each inside a machine build slot.
func (w *Watcher) runJobs(ctx context.Context, jobs []Job, dryRun bool) (Result, error) {
	result := Result{Discovered: jobs}
	// full: every build slot was taken. loaded: the machine's load outlasted
	// the admission wait. Either way the rest of the tick is deferred rather
	// than each job sitting through the same bound behind the same machine.
	full, loaded := false, false
	docker := w.dockerProbe(ctx)
	seen := discoveries{}
	if !dryRun {
		seen = loadDiscoveries(w.Dir)
		defer func() {
			if err := seen.save(w.Dir, w.now()); err != nil {
				w.logger().Debug("could not record when jobs were discovered", "err", err)
			}
		}()
	}
	claimed := w.claimRequests(jobs, dryRun)
	for _, i := range w.rerunsLast(jobs, claimed) {
		job := jobs[i]
		verdict, wait := w.coverage(job)
		asked := claimed[i]
		if asked != nil {
			w.logger().Info("running on the operator's retry request", "ref", job.Ref,
				"sha", run.ShortSHA(job.SHA), "request", asked.ID, "reason", asked.Reason)
			verdict, wait = engine.Build, 0
		}
		if verdict == engine.AwaitStatement && !dryRun {
			verdict = w.awaitStatement(ctx, job)
		}
		if verdict == engine.Republish && !dryRun {
			// A proof that only failed to publish is published without the
			// gate, and without a build slot: it is a push, not a build
			// (#188). Refused, it is a gate again, on the usual backoff.
			outcome, ok, busy := w.republish(ctx, job)
			if busy != nil {
				// A publish or a trusted start holds the publish lock: the
				// republish waits for the next tick, as a build would.
				w.logger().Info("deferring to the next tick: the publish lock is held",
					"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "busy", busy)
				result.Deferred = append(result.Deferred, job)
				continue
			}
			if ok {
				result.Executed = append(result.Executed, outcome)
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				continue
			}
			verdict, wait = engine.DecideGate(w.Store, job.SHA, job.Ref, w.now(), w.Engine.Inputs(w.Pipeline))
		}
		var discovered time.Time
		if verdict == engine.Build && !dryRun {
			discovered = seen.first(job, w.now())
			// A pull request whose own trusted note stands in for its gate
			// runs before admission, without a slot, also when every slot
			// is held (#398). One at a time: the tick holds the repository.
			if outcome, ok := w.slotless(ctx, job, discovered, asked); ok {
				result.Executed = append(result.Executed, outcome)
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				continue
			}
		}
		tools := verdict == engine.Build && asked == nil && !dryRun &&
			engine.ToolsRerun(w.Store, job.SHA, job.Ref, w.Engine.Inputs(w.Pipeline))
		if tools && !w.machineIdle(ctx, job) {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			// A commit red on its own merits, run again only because the
			// tools changed, comes last (#414): every box has such commits
			// after an update.
			w.logger().Info("a rerun because kiln's tools changed waits for an idle machine",
				"ref", job.Ref, "sha", run.ShortSHA(job.SHA))
			w.withdraw(ctx, job)
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			result.Waiting = append(result.Waiting, Wait{Job: job, Idle: true})
			continue
		}
		if verdict == engine.Build && asked == nil && !dryRun && w.RerunRedWhenIdle &&
			engine.RedRerun(w.Store, job.SHA, job.Ref) && !w.machineIdle(ctx, job) {
			if ctx.Err() != nil {
				// Stopped while the queue was asked: not "busy", the end
				// of the tick.
				return result, ctx.Err()
			}
			// A red head, unchanged, waits for an idle machine (#412). Said
			// every tick, never dropped: it runs once nobody waits. After
			// the slotless try: a trusted note needs no slot, so a busy
			// machine never holds it back.
			w.logger().Info("red pull request head waits for an idle machine to run again",
				"ref", job.Ref, "sha", run.ShortSHA(job.SHA))
			w.withdraw(ctx, job)
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			result.Waiting = append(result.Waiting, Wait{Job: job, Idle: true})
			continue
		}
		switch {
		case verdict == engine.Built:
			delete(seen, discoveryKey(job))
			result.Skipped = append(result.Skipped, job)
			continue
		case verdict == engine.Backoff || verdict == engine.Settled || verdict == engine.Stopped ||
			verdict == engine.Exhausted || verdict == engine.AwaitStatement:
			result.Waiting = append(result.Waiting, Wait{
				Job: job, Retry: wait, Settled: verdict == engine.Settled, Stopped: verdict == engine.Stopped,
				Exhausted: verdict == engine.Exhausted,
			})
			continue
		case dryRun:
			result.Executed = append(result.Executed, Outcome{Job: job})
			continue
		case full || loaded:
			// The machine was full or loaded a moment ago. Waiting the whole
			// bound again per job would hold this repository's lock for an
			// hour behind a machine already known to be busy. The job still
			// takes its place in line, so the next tick does not ask from the
			// back (#180).
			w.reserve(ctx, job, &result)
			continue
		}
		if w.Pipeline.NeedsDocker(job.Event.String(), !w.PlanImages) && docker() != nil {
			result.Deferred = append(result.Deferred, job)
			continue
		}

		// Admission: a gate started on a loaded machine fails on deadlines
		// that have nothing to do with the change (ADR 0003). The wait for
		// the load holds a place in the queue and no slot (#182). The time
		// spent here is the run's queue time.
		queued := time.Now()
		slot, err := w.admit(ctx, job)
		switch {
		case errors.Is(err, ports.ErrNoBuildSlot):
			full = true
			w.logger().Info("deferring to the next tick: no build slot free",
				"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "busy", err)
			w.deferred(job, err, &result)
			continue
		case errors.Is(err, ports.ErrMachineLoaded):
			loaded = true
			w.logger().Info("deferring to the next tick: machine load",
				"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "busy", err)
			w.deferred(job, err, &result)
			continue
		case errors.Is(err, ports.ErrSuperseded):
			// Not the machine's state, so the rest of the tick still asks.
			result.Superseded = append(result.Superseded, job)
			continue
		case err != nil:
			return result, err
		}

		// The tick asked the remote once, before this job waited behind
		// the others and for its slot: a pull request may have moved on
		// meanwhile, and a run of its old head counts for nothing (#245).
		if head, moved := w.headMoved(ctx, job); moved {
			_ = slot.Release()
			w.logger().Info("superseded: the pull request's head moved on while it waited; not building",
				"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "head", run.ShortSHA(head))
			result.Superseded = append(result.Superseded, job)
			continue
		}

		var turn ports.BuildSlot
		if tools {
			// One tools rerun at a time across the boxes: another box's
			// holds the turn, so this one waits for the next tick.
			if turn, err = w.toolsTurn(job); err != nil {
				_ = slot.Release()
				if errors.Is(err, ports.ErrNoBuildSlot) {
					w.logger().Info("a rerun because kiln's tools changed waits for another box's to end",
						"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "busy", err)
				} else {
					w.logger().Warn("could not take the boxes' tools-rerun turn; the rerun waits for the next tick",
						"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "err", err)
				}
				result.Waiting = append(result.Waiting, Wait{Job: job, Idle: true})
				continue
			}
		}

		if asked != nil {
			// Used once, from the moment its run starts: a run deferred
			// above keeps the request for the next tick. One that cannot be
			// used up is not acted on, or it would run on every tick; the
			// job waits as it would have, and the tick goes on.
			if err := w.Retries.Consume(asked.ID, w.now()); err != nil {
				_ = slot.Release()
				w.logger().Warn("retry request not acted on: it could not be used up", "request", asked.ID,
					"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "err", err)
				result.Waiting = append(result.Waiting, Wait{Job: job, Retry: wait})
				continue
			}
		}
		outcome, superseded := w.executeWatched(ctx, job,
			attempt{queued: time.Since(queued), discovered: discovered, slot: slot, retry: asked})
		_ = slot.Release()
		if turn != nil {
			_ = turn.Release()
		}
		if superseded {
			result.Superseded = append(result.Superseded, job)
		} else {
			result.Executed = append(result.Executed, outcome)
		}

		// A cancelled context means the operator pressed Ctrl-C or the
		// deadline passed. Continuing would run the remaining jobs against a
		// dead context and record a cascade of confusing failures.
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
	}
	result.Busy = full || loaded
	return result, nil
}

// claimRequests decides, before any job runs, which of the tick's jobs the
// operator's retry requests run (ADR 0018). A request names a commit, and a
// commit can be several jobs: a release tag usually sits on the tracked
// branch's head. It retries a failure and nothing else, so among the jobs
// with its commit it goes to one whose latest run on its ref failed, the
// first in the tick's job order (the tracked branch, then tags, then pull
// requests). Several requests for one commit go to its failed jobs one each,
// oldest request first. A request no failed job takes is used up and said
// once: the commit succeeded, or never ran, on every ref the box builds it
// as, and nothing is published twice. A request whose commit is no job of
// this tick waits. The map is by job index; a claimed request is used up
// only when its run starts, so a run deferred keeps it for the next tick.
func (w *Watcher) claimRequests(jobs []Job, dryRun bool) map[int]*run.RetryRequest {
	claimed := map[int]*run.RetryRequest{}
	requested := w.retryRequests()
	if len(requested) == 0 {
		return claimed
	}
	matched := map[string]bool{}
	for i, job := range jobs {
		queue := requested[job.SHA]
		if len(queue) == 0 && !matched[job.SHA] {
			continue
		}
		matched[job.SHA] = true
		if len(queue) == 0 || !w.failedLast(job) {
			continue
		}
		claimed[i] = &queue[0]
		requested[job.SHA] = queue[1:]
	}
	log := w.logger()
	for commit, queue := range requested {
		for _, r := range queue {
			if !matched[commit] {
				log.Info("retry request waits: its commit is no head this box builds now", "request", r.ID,
					"sha", run.ShortSHA(commit))
				continue
			}
			log.Info("retry request used up: the commit has no failed run to retry on any ref this box builds it as",
				"request", r.ID, "sha", run.ShortSHA(commit))
			if dryRun {
				continue
			}
			if err := w.Retries.Consume(r.ID, w.now()); err != nil {
				log.Warn("retry request could not be used up", "request", r.ID, "err", err)
			}
		}
	}
	return claimed
}

// failedLast says whether job's latest run on its ref failed: waiting for
// its retry, or due one now.
func (w *Watcher) failedLast(job Job) bool {
	verdict, _ := engine.Decide(w.Store, job.SHA, job.Ref, w.now(), w.Engine.Inputs(w.Pipeline))
	switch verdict {
	case engine.Backoff, engine.Settled, engine.Stopped, engine.Exhausted, engine.Republish, engine.AwaitStatement:
		return true
	case engine.Build:
		return engine.LatestFailed(w.Store, job.SHA, job.Ref)
	}
	return false
}

// retryRequests are the operator's pending requests for this repository,
// by commit, oldest first (ADR 0018). A directory the box cannot trust is
// logged and read as none: a request never makes a tick fail.
func (w *Watcher) retryRequests() map[string][]run.RetryRequest {
	out := map[string][]run.RetryRequest{}
	if w.Retries == nil {
		return out
	}
	pending, err := w.Retries.Pending(w.Repo, w.now())
	if err != nil {
		w.logger().Warn("not reading retry requests", "err", err)
		return out
	}
	for _, r := range pending {
		out[r.Commit] = append(out[r.Commit], r)
	}
	return out
}

// coverage asks the ledger whether this job needs a run now.
func (w *Watcher) coverage(job Job) (engine.Verdict, time.Duration) {
	log := w.logger()
	verdict, wait := engine.Decide(w.Store, job.SHA, job.Ref, w.now(), w.Engine.Inputs(w.Pipeline))
	switch verdict {
	case engine.Built:
		log.Debug("already built", "ref", job.Ref, "sha", run.ShortSHA(job.SHA))
	case engine.Backoff:
		// A failing commit is not retried every tick. Without this a pull
		// request whose gate fails is re-gated forever, which on a real
		// box meant 205 failed runs in an afternoon.
		//
		// Info, not debug: a commit held back by a failure is something an
		// operator reading the box log has to be able to see, every tick.
		log.Info("failed recently", "ref", job.Ref, "sha", run.ShortSHA(job.SHA),
			"wait", engine.DescribeBackoff(wait))
	case engine.Settled:
		// The commit failed on its own merits. Running it again with the
		// same kiln, tools and pipeline would only repeat the verdict.
		log.Debug("failed on this commit, waiting for a change", "ref", job.Ref,
			"sha", run.ShortSHA(job.SHA), "wait", engine.DescribeBackoff(wait))
	case engine.Stopped:
		// Info, like a backoff: an operator wondering why a commit is never
		// gated again has to find the answer in the box log (#211).
		log.Info("not retrying: the gate oversubscribes the machine by itself; "+
			"cap its parallelism and push, or retry by hand with kiln run",
			"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "runs", engine.SelfOversubscribedLimit,
			"wait", engine.DescribeBackoff(wait))
	case engine.Exhausted:
		// Info: an operator has to see why a commit is no longer retried
		// hourly, and that the box, not the commit, keeps failing it.
		log.Info("failed too often for the box's reasons; retrying daily",
			"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "runs", engine.EnvironmentRetryLimit,
			"wait", engine.DescribeBackoff(wait))
	}
	return verdict, wait
}

// machineIdle reports whether no build but job's own waits for the machine
// and a build slot is free (#412). What can't be told counts as busy: the
// rerun waits for the next tick, it is never lost.
func (w *Watcher) machineIdle(ctx context.Context, job Job) bool {
	if w.Line != nil {
		n, err := w.Line.Others(ctx, w.queueEntry(ctx, job))
		if err != nil || n > 0 {
			return false
		}
	}
	if w.Admission.Slots != nil && w.Admission.Slots.Probe() != nil {
		return false
	}
	return true
}

// rerunsLast is the order a tick runs its jobs in: as found, but a rerun
// that may wait for an idle machine after all the rest, so fresh work found
// in the same tick goes first (#414). The machine's queue only sees work
// that asked for a slot, not what this tick has still to ask.
func (w *Watcher) rerunsLast(jobs []Job, claimed map[int]*run.RetryRequest) []int {
	inputs := w.Engine.Inputs(w.Pipeline)
	first, last := make([]int, 0, len(jobs)), []int{}
	for i, j := range jobs {
		// A person asked for it: it keeps its place.
		comesLast := engine.ToolsRerun(w.Store, j.SHA, j.Ref, inputs) || (w.RerunRedWhenIdle && engine.RedRerun(w.Store, j.SHA, j.Ref))
		if claimed[i] == nil && comesLast {
			last = append(last, i)
			continue
		}
		first = append(first, i)
	}
	return append(first, last...)
}

// withdraw gives up the place job's ref may keep in the machine's line from
// an earlier deferral: a rerun held for an idle machine comes last, and a
// place kept would count against another held rerun's idle check, each
// holding the other back (#414).
func (w *Watcher) withdraw(ctx context.Context, job Job) {
	if w.Line == nil {
		return
	}
	if err := w.Line.Withdraw(ctx, w.queueEntry(ctx, job)); err != nil {
		w.logger().Debug("could not give up the held rerun's place in line", "ref", job.Ref, "err", err)
	}
}

// ToolsTurn is a turn one holder at a time takes across the boxes.
type ToolsTurn interface {
	// TryTake takes the turn, or fails with ports.ErrNoBuildSlot while
	// someone else holds it.
	TryTake(holder string) (ports.BuildSlot, error)
}

// toolsTurn takes the boxes' tools-rerun turn for job; none set, a turn of
// no one's.
func (w *Watcher) toolsTurn(job Job) (ports.BuildSlot, error) {
	if w.ToolsTurn == nil {
		return noTurn{}, nil
	}
	return w.ToolsTurn.TryTake("kiln watch " + w.Dir + " " + job.Label)
}

// noTurn is the turn handed out when no turn is shared.
type noTurn struct{}

func (noTurn) Release() error { return nil }

// awaitStatement asks whether a commit waiting for its statement, or red
// for one, has something new to judge (ADR 0022): Build when it has, else
// it keeps waiting, with nothing recorded. One read of the remote's note.
func (w *Watcher) awaitStatement(ctx context.Context, job Job) engine.Verdict {
	log := w.logger()
	moved, err := w.Engine.StatementMoved(ctx, engine.Request{
		SHA: job.SHA, Event: job.Event, Fork: job.Fork, Ref: job.Ref,
		Repo: w.Repo, Dir: w.Dir, Pipeline: w.Pipeline,
	})
	switch {
	case err != nil:
		log.Info("could not read the commit's statement; asking again at the next tick",
			"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "err", err)
		return engine.AwaitStatement
	case moved:
		log.Info("the commit's statement changed, or its wait ended: judging it",
			"ref", job.Ref, "sha", run.ShortSHA(job.SHA))
		return engine.Build
	}
	log.Debug("the commit's statement is unchanged", "ref", job.Ref, "sha", run.ShortSHA(job.SHA))
	return engine.AwaitStatement
}

// admit waits for job's turn on the machine and returns a held build slot.
//
// Per job, and only around the build: discovery and a fetch cost the machine
// nothing worth limiting, and a tick holding a slot across several jobs would
// starve every other box for as long as it ran. Each job joins the back of
// the line, so a box with a backlog takes turns with the others.
//
// ErrNoBuildSlot and ErrMachineLoaded are deferrals, not failures: nothing is
// recorded, so the commit is neither blamed nor backed off and the next tick
// finds it unbuilt. Any other error is the machine's fault and fails the tick
// loudly: building anyway would quietly remove the limit, and recording it
// would blame the commit.
func (w *Watcher) admit(ctx context.Context, job Job) (ports.BuildSlot, error) {
	return w.gate().Admit(ctx, w.queueEntry(ctx, job), "ref", job.Ref, "sha", run.ShortSHA(job.SHA))
}

func (w *Watcher) gate() admission.Gate {
	gate := w.Admission
	gate.Log = w.logger()
	return gate
}

// queueEntry is job's place in the machine's line: its repository and ref,
// so the place is the ref's across ticks and restarts, and a newer head of
// the ref takes it over (#180). The tick just fetched job's revision as the
// ref's head, which settles a force-push the history cannot.
func (w *Watcher) queueEntry(ctx context.Context, job Job) ports.QueueEntry {
	repo := w.Repo
	if repo == "" {
		repo = w.Dir
	}
	return ports.QueueEntry{
		Holder:     "kiln watch " + w.Dir + " " + job.Label,
		Repo:       repo,
		Ref:        job.Ref,
		SHA:        job.SHA,
		Priority:   w.priority(job),
		Fetched:    true,
		Supersedes: admission.Supersedes(ctx, w.ancestry(), w.Dir, job.SHA, true),
		Due:        w.nextTick(),
	}
}

// DemoteAfter is how many failed runs of the same pull request head put it
// behind fresh work in the admission line (#203).
const DemoteAfter = 2

// priority is job's place in the machine's line: its event's, except a pull
// request head that has failed DemoteAfter times or more, which waits behind
// every fresh pull request. It still builds when nothing fresher waits, so a
// blocked commit is never dropped. The default branch and tags are never
// demoted: they are what ships.
func (w *Watcher) priority(job Job) ports.QueuePriority {
	p := admission.PriorityFor(job.Event)
	if p != ports.PriorityChange {
		return p
	}
	if n := engine.BoxFailures(w.Store, job.SHA, job.Ref); n >= DemoteAfter {
		w.logger().Debug("waiting behind fresh work: this head has failed before",
			"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "failures", n)
		return ports.PriorityRetry
	}
	return p
}

// nextTick is when this box's next tick is due, or zero when it does not
// know its interval.
func (w *Watcher) nextTick() time.Time {
	if w.TickEvery <= 0 || w.tickStarted.IsZero() {
		return time.Time{}
	}
	return w.tickStarted.Add(w.TickEvery)
}

// ancestry is the watcher's git, or nil without one.
func (w *Watcher) ancestry() admission.Ancestry {
	if w.Git == nil {
		return nil
	}
	return w.Git
}

// deferred records a job whose wait ran out, with its place in line when it
// kept one.
func (w *Watcher) deferred(job Job, err error, result *Result) {
	result.Deferred = append(result.Deferred, job)
	var d *admission.Deferral
	if errors.As(err, &d) && d.Kept {
		result.Queued = append(result.Queued, Queued{Job: job, Place: d.Place})
	}
}

// reserve defers a job without waiting, keeping its place in line. A place
// that cannot be kept is logged, not fatal: the job is deferred either way.
// A job whose ref has a newer revision in line is stale, not deferred.
func (w *Watcher) reserve(ctx context.Context, job Job, result *Result) {
	if w.Admission.Queue == nil {
		result.Deferred = append(result.Deferred, job)
		return
	}
	place, err := w.gate().Reserve(ctx, w.queueEntry(ctx, job))
	switch {
	case errors.Is(err, ports.ErrSuperseded):
		w.logger().Info("superseded: a newer revision of this ref is already in line; not building",
			"ref", job.Ref, "sha", run.ShortSHA(job.SHA))
		result.Superseded = append(result.Superseded, job)
		return
	case err != nil:
		w.logger().Warn("could not keep a place in the build queue", "ref", job.Ref, "err", err)
		result.Deferred = append(result.Deferred, job)
		return
	}
	result.Deferred = append(result.Deferred, job)
	result.Queued = append(result.Queued, Queued{Job: job, Place: place})
}

// DefaultHeadCheck is how often a running pull request job asks whether its
// head moved on: one ls-remote a minute, against a run that holds the
// machine's build slot for many.
const DefaultHeadCheck = time.Minute

// errHeadMoved cancels a run whose pull request head moved on.
var errHeadMoved = errors.New("the pull request's head moved on")

// headMoved reports whether a pull request job's ref names another commit on
// the remote now, and which. A remote that cannot be asked is no answer: the
// job builds, as it did before it could ask. Only pull requests: a branch
// build of a commit the branch has passed still decides what was published
// from it, and a tag names one commit.
func (w *Watcher) headMoved(ctx context.Context, job Job) (string, bool) {
	if job.Event != isolation.EventPullRequest || w.Git == nil {
		return "", false
	}
	// Only the pull request's own ref: the branch listing needs the
	// remote's branch commit in the clone, and fails whenever main moved
	// since the last fetch, which is when heads move most.
	head, found, err := w.Git.RemoteTip(ctx, w.remote(), job.Ref)
	if err != nil {
		w.logger().Debug("could not ask whether a pull request's head moved", "ref", job.Ref, "err", err)
		return "", false
	}
	if !found {
		// A pull request's head ref outlives the pull request, so a missing
		// one is the remote's oddity, not a newer head: build, as when the
		// remote cannot be asked.
		w.logger().Debug("the remote has no ref for this pull request's head; building it", "ref", job.Ref)
		return "", false
	}
	return head, head != job.SHA
}

// executeWatched builds one job; a pull request job's head is asked about
// every HeadCheck while it runs, and a head that moved on cancels the run
// (#245). superseded reports that it did: the run is recorded as such, not as
// the commit's failure, and the slot goes back at once.
func (w *Watcher) executeWatched(ctx context.Context, job Job, at attempt) (Outcome, bool) {
	if job.Event != isolation.EventPullRequest {
		return w.execute(ctx, job, at), false
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	every := w.HeadCheck
	if every <= 0 {
		every = DefaultHeadCheck
	}
	done := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-runCtx.Done():
				return
			case <-tick.C:
				if head, moved := w.headMoved(runCtx, job); moved {
					w.logger().Info("superseded: the pull request's head moved on during its run; cancelling it",
						"ref", job.Ref, "sha", run.ShortSHA(job.SHA), "head", run.ShortSHA(head))
					cancel(errHeadMoved)
					return
				}
			}
		}
	}()
	outcome := w.execute(runCtx, job, at)
	close(done)
	<-watched
	if !w.cancelledForHead(ctx, runCtx, outcome) {
		return outcome, false
	}
	if r := outcome.Run; r != nil {
		r.Fail(fmt.Errorf("cancelled: %w; its new head is built instead", errHeadMoved))
		r.Cause = run.CauseSuperseded
		if err := w.Store.Save(r); err != nil {
			w.logger().Warn("could not record the cancelled run as superseded", "run", r.ID, "err", err)
		}
	}
	return outcome, true
}

// cancelledForHead reports that the head check's cancellation is what ended
// the run (#247 review). A check that fires as the run finishes cancels a
// context nobody reads any more: a run that passed keeps its record. And a
// run the git or tool guard caught keeps its tamper finding whatever else
// happened, or an author could hide tampering by pushing again.
func (w *Watcher) cancelledForHead(ctx, runCtx context.Context, outcome Outcome) bool {
	if ctx.Err() != nil || !errors.Is(context.Cause(runCtx), errHeadMoved) {
		return false
	}
	r := outcome.Run
	if r != nil && r.Phase != run.PhaseFailed {
		return false
	}
	if errors.Is(outcome.Err, ports.ErrGitTampered) || errors.Is(outcome.Err, ports.ErrToolTampered) {
		return false
	}
	if r != nil && (strings.Contains(r.Error, ports.ErrGitTampered.Error()) || strings.Contains(r.Error, ports.ErrToolTampered.Error())) {
		return false
	}
	return errors.Is(outcome.Err, context.Canceled) || errors.Is(outcome.Err, errHeadMoved)
}

// attempt is what the tick knows about a job's run before it starts: how
// long it waited, when the job was first eligible, and the slot admission
// handed it, which says what the wait was for (#192).
type attempt struct {
	queued     time.Duration
	discovered time.Time
	slot       ports.BuildSlot
	// retry is the operator's request this run answers, if any.
	retry *run.RetryRequest
}

// execute builds one job.
func (w *Watcher) execute(ctx context.Context, job Job, at attempt) Outcome {
	log := w.logger()
	log.Info("building", "ref", job.Ref, "sha", run.ShortSHA(job.SHA),
		"event", job.Event.String(), "fork", job.Fork)

	req := engine.Request{
		Slot:       at.slot,
		SHA:        job.SHA,
		Event:      job.Event,
		Fork:       job.Fork,
		Ref:        job.Ref,
		Repo:       w.Repo,
		Dir:        w.Dir,
		Pipeline:   w.Pipeline,
		Output:     w.Output,
		Queued:     at.queued,
		Discovered: at.discovered,
		Retry:      at.retry,
	}
	if waits, ok := admission.WaitsOf(at.slot); ok {
		req.Admitted, req.LoadWait, req.SlotWait = true, waits.Load, waits.Slot
	}
	r, runErr := w.Engine.Execute(ctx, req)
	if runErr != nil {
		log.Error("job failed", "ref", job.Ref, "sha", run.ShortSHA(job.SHA), "err", runErr)
	}
	return Outcome{Job: job, Run: r, Err: runErr}
}

// slotless runs a pull request whose own trusted note stands in for its
// gate without a build slot (#398). ok is false when the engine gave the
// job back unstarted: it needs a slot, and is admitted like any build.
func (w *Watcher) slotless(ctx context.Context, job Job, discovered time.Time, asked *run.RetryRequest) (Outcome, bool) {
	if job.Event != isolation.EventPullRequest {
		return Outcome{}, false
	}
	r, err := w.Engine.Execute(ctx, engine.Request{
		SHA: job.SHA, Event: job.Event, Fork: job.Fork, Ref: job.Ref,
		Repo: w.Repo, Dir: w.Dir, Pipeline: w.Pipeline, Output: w.Output,
		Discovered: discovered, Retry: asked, Slotless: true,
	})
	if errors.Is(err, engine.ErrNeedsSlot) {
		w.logger().Debug("needs a build slot", "ref", job.Ref, "sha", run.ShortSHA(job.SHA), "why", err)
		return Outcome{}, false
	}
	if err != nil {
		w.logger().Error("job failed", "ref", job.Ref, "sha", run.ShortSHA(job.SHA), "err", err)
	} else {
		w.logger().Info("a trusted note stands in for the gate; ran without a build slot",
			"ref", job.Ref, "sha", run.ShortSHA(job.SHA))
	}
	return Outcome{Job: job, Run: r, Err: err}, true
}

// republish publishes the proof an earlier run of the job left on the box.
// ok is false when the engine refused before doing anything, and the job
// goes back to the gate. A republish takes no build slot, but its start
// checks hold the publish lock as a build's do: busy is the lock's holder
// when it is held, and nothing ran.
func (w *Watcher) republish(ctx context.Context, job Job) (out Outcome, ok bool, busy error) {
	log := w.logger()
	var slot ports.BuildSlot
	if w.Admission.Publish != nil {
		held, err := w.Admission.Publish.TryTake("kiln watch " + w.Dir + " republish " + job.Label)
		if err != nil {
			return Outcome{}, false, err
		}
		checks := &startChecksOnly{held: held}
		slot = checks
		defer func() { _ = checks.Release() }()
	}
	r, err := w.Engine.Republish(ctx, engine.Request{
		SHA: job.SHA, Event: job.Event, Fork: job.Fork, Ref: job.Ref,
		Repo: w.Repo, Dir: w.Dir, Pipeline: w.Pipeline, Output: w.Output, Slot: slot,
	})
	if errors.Is(err, engine.ErrNotRepublishable) {
		log.Info("proof not republishable; the gate runs instead", "ref", job.Ref,
			"sha", run.ShortSHA(job.SHA), "why", err)
		return Outcome{}, false, nil
	}
	if err != nil {
		log.Error("republish failed", "ref", job.Ref, "sha", run.ShortSHA(job.SHA), "err", err)
	}
	return Outcome{Job: job, Run: r, Err: err}, true, nil
}

// startChecksOnly is the publish lock held for a run without a build slot:
// the engine gives it back when the start checks end
// (ports.StartChecks).
type startChecksOnly struct{ held ports.BuildSlot }

func (s *startChecksOnly) Release() error {
	s.EndStartChecks()
	return nil
}

func (s *startChecksOnly) HoldsPublishLock() bool { return s.held != nil }

func (s *startChecksOnly) EndStartChecks() {
	if s.held != nil {
		_ = s.held.Release()
		s.held = nil
	}
}

// Every loops Once until the context is cancelled. The first tick runs
// immediately: an operator who starts a watcher wants to know now whether it
// works, not in a minute.
func (w *Watcher) Every(ctx context.Context, interval time.Duration, dryRun bool) error {
	if interval <= 0 {
		return errors.New("watch: interval must be positive")
	}
	w.TickEvery = interval
	log := w.logger()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		res, err := w.tickLocked(ctx, dryRun)
		switch {
		case errors.Is(err, context.Canceled):
			return nil
		case err != nil:
			// A tick that could not even discover work — no network, a broken
			// remote — is logged and retried on the next interval rather than
			// killing the loop. An unattended watcher that exits on the first
			// flaky fetch is worse than one that keeps trying.
			log.Error("tick failed", "err", err)
		default:
			log.Debug("tick complete",
				"discovered", len(res.Discovered), "skipped", len(res.Skipped), "waiting", len(res.Waiting),
				"executed", len(res.Executed), "failed", res.Failures(),
				"deferred", len(res.Deferred))
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// rotateLog keeps the box log bounded.
//
// A box's stdout and stderr are appended to .kiln/box.log by launchd or
// systemd, and neither ever rotates it: one box reached 14 MB of log over a
// few months of half-hourly ticks. First in the tick, under the repository
// lock and before anything else has written, so the rotated generation ends
// on a whole tick and the live file starts with one — and so a box whose
// fetch fails every tick, which is the log that grows fastest, still rotates.
//
// Never fatal, like reap and prune: a log that cannot be trimmed is an
// inconvenience, a tick that cannot build is an outage.
func (w *Watcher) rotateLog(ctx context.Context) {
	if w.Logs == nil {
		return
	}
	moved, err := w.Logs.Rotate(ctx)
	if err != nil {
		w.logger().Warn("could not rotate the box log", "err", err)
		return
	}
	if moved > 0 {
		w.logger().Info("rotated the box log", "bytes", moved)
	}
}

// reap collects worktrees abandoned by killed runs.
//
// Once per tick, under the lock, before any work: a box building all day for
// months accumulates leavings from SIGKILLs and OOM kills that no run's own
// cleanup could have handled, and nothing else ever collects them. The disk
// fills quietly and the first symptom is an unrelated build failing.
//
// Never fatal. Housekeeping that could fail the tick would be the
// housekeeping causing the outage it exists to prevent.
func (w *Watcher) reap(ctx context.Context) {
	if w.Worktrees == nil {
		return
	}
	removed, err := w.Worktrees.Reap(ctx, w.Dir, 0)
	if err != nil {
		w.logger().Warn("could not reap abandoned worktrees", "err", err)
		return
	}
	if removed > 0 {
		w.logger().Info("reaped abandoned worktrees", "removed", removed)
	}
}

// prune reclaims the disk docker holds.
//
// Beside the worktree reaper and for the same reason, but the numbers are
// lopsided: checkouts are megabytes and docker is usually gigabytes of images
// on top of several more of build cache. Collecting one without the other
// reclaims the smaller half.
//
// Never fatal, and never wider than what this pipeline publishes.
func (w *Watcher) prune(ctx context.Context) {
	if w.Pruner == nil {
		return
	}

	images := w.Pipeline.PrunableImages()
	repos := make([]string, 0, len(images))
	keep := 0
	for image, n := range images {
		repos = append(repos, image)
		// One retention across the sweep; per-image limits differing would be
		// a refinement nobody has asked for.
		if n > keep {
			keep = n
		}
	}
	sort.Strings(repos)

	res, err := w.Pruner.Prune(ctx, ports.PruneOptions{
		Repos:            repos,
		Keep:             keep,
		BuildCacheMaxAge: w.BuildCacheMaxAge,
	})
	if err != nil {
		w.logger().Warn("could not prune", "err", err)
		return
	}
	if len(res.Removed) > 0 || res.CacheFreed != "" {
		w.logger().Info("pruned",
			"images", len(res.Removed), "kept", res.Kept, "cache", res.CacheFreed)
	}
}

// trimGoCache bounds the Go build cache kiln's own builds write.
//
// The third housekeeping sweep, and on a Go box the largest: `go test -race`
// on every commit grew a shared cache by ~35 GB in twelve hours, which an
// external script had to trim. Before the jobs rather than after, like the
// other two, so a tick that dies mid-build has still made room.
//
// Never fatal: a cache that cannot be trimmed costs disk, and a tick that
// refused to build over it would cost the pipeline.
func (w *Watcher) trimGoCache(ctx context.Context) {
	if w.GoCache == nil {
		return
	}
	res, err := w.GoCache.Trim(ctx)
	if err != nil {
		w.logger().Warn("could not trim the go build cache", "err", err)
	}
	if res.Files > 0 {
		w.logger().Info("trimmed go build cache", "files", res.Files, "freed", humanBytes(res.Freed),
			"total_cap", humanBytes(res.TotalCap), "free_space", humanBytes(res.FreeSpace))
	}
	if res.FloorMissed {
		w.logger().Warn("the go build caches hold only entries under an hour old, and the disk is still under "+
			"KILN_GOCACHE_MIN_FREE: the space is used somewhere else", "freed", humanBytes(res.Freed))
	}
	for _, n := range res.Notes {
		w.logger().Warn("go build cache trim: " + n)
	}
	if res.Skipped != "" {
		w.logger().Debug("go build caches across boxes not trimmed this tick", "why", res.Skipped)
	}
}

// humanBytes renders a size in binary units, the way du -h would.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// checkDisk refuses a tick on a box too full to finish one.
//
// Before this, a full disk failed every job in the tick with the linker's
// "no space left on device", and recorded each failure against a commit that
// had done nothing wrong. One refused tick says what is actually wrong.
func (w *Watcher) checkDisk() error {
	if w.Health == nil || w.MinFree == 0 || w.Dir == "" {
		return nil
	}
	free, err := w.Health.FreeBytes(w.Dir)
	if err != nil {
		// A check that cannot look is not a reason to stop building.
		w.logger().Warn("could not read free disk space", "err", err)
		return nil
	}
	if free < w.MinFree {
		return fmt.Errorf("%w: %s free, below the %s minimum (KILN_MIN_FREE_GB)",
			ports.ErrBoxNotReady, humanBytes(int64(min(free, math.MaxInt64))), humanBytes(int64(min(w.MinFree, math.MaxInt64))))
	}
	return nil
}

// dockerProbe returns a check that asks the daemon at most once per tick, and
// only if some job needs it: a tick of prove-only jobs never pays for it.
func (w *Watcher) dockerProbe(ctx context.Context) func() error {
	var (
		asked bool
		err   error
	)
	return func() error {
		if w.Health == nil {
			return nil
		}
		if !asked {
			asked = true
			if err = w.Health.DockerReady(ctx); err != nil {
				w.logger().Warn("deferring jobs that need docker", "err", err)
			}
		}
		return err
	}
}

// tickLocked runs one tick under the repository lock.
//
// Per tick rather than for the loop's lifetime: a watcher that held the lock
// while sleeping would shut out an operator's `kiln run` for as long as it
// ran, which is not what serialising builds is meant to cost.
func (w *Watcher) tickLocked(ctx context.Context, dryRun bool) (Result, error) {
	if dryRun || w.Dir == "" {
		return w.Once(ctx, dryRun)
	}

	l, err := w.Locks.TryAcquire(w.Dir, "kiln watch --every")
	if errors.Is(err, ports.ErrRepoBusy) {
		// Something else is working this repository. Skipping is the whole
		// point; the next tick will find whatever is left.
		w.logger().Info("skipping tick: another kiln holds this repository",
			"holder", w.Locks.HolderOf(w.Dir))
		return Result{}, nil
	}
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = l.Release() }()

	return w.Once(ctx, dryRun)
}

// fetch updates the local refs discovery reads.
//
// Three fetches rather than one, because they fail independently: a repository
// with no pull requests, or a non-GitHub remote that has no refs/pull/*, must
// still get its branch built. Only the branch fetch is fatal.
func (w *Watcher) fetch(ctx context.Context, pulls openPulls) error {
	remote := w.remote()
	branch := w.Pipeline.Watch.Ref
	if branch == "" {
		branch = "main"
	}
	log := w.logger()

	if err := w.fetchWithRetry(ctx, remote,
		fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", branch, remote, branch)); err != nil {
		return fmt.Errorf("watch: fetch %s/%s: %w", remote, branch, err)
	}

	if w.BranchesOnly {
		return nil
	}

	if w.Pipeline.WatchPullRequests() {
		w.fetchPulls(ctx, remote, pulls)
	}
	if w.Pipeline.WatchTags() {
		if err := w.fetchWithRetry(ctx, remote, "+refs/tags/*:refs/tags/*"); err != nil {
			log.Debug("could not fetch tags", "remote", remote, "err", err)
		}
	}
	return nil
}

// fetchPulls parks the pull request heads discovery will consider.
//
// GitHub keeps refs/pull/N/head for every pull request ever opened, so the
// wildcard fetches the repository's whole history of them every tick for
// discovery to throw nearly all of it away — 372 skipped against one build,
// every thirty minutes, on one box here. When the API has said which are open,
// only those are fetched, and the parked heads of the rest are dropped so the
// local namespace stops growing.
//
// Without that answer nothing is known to be closed, and the wildcard is kept
// exactly: it is how a tokenless box still sees the pull request opened since
// its baseline, and why pullDecision and the baseline exist at all.
func (w *Watcher) fetchPulls(ctx context.Context, remote string, pulls openPulls) {
	log := w.logger()
	if pulls.authoritative {
		err := w.fetchOpenPulls(ctx, remote, pulls)
		if err == nil {
			w.dropClosedPulls(ctx, pulls)
			return
		}
		// A fetch by number fails whole when any one ref is missing — a remote
		// that is not the repository the token answers for, say. That must
		// cost the narrowing, not the pull requests.
		log.Warn("could not fetch the open pull requests by number; fetching every pull ref",
			"remote", remote, "err", err)
	}
	// GitHub exposes pull request heads as refs/pull/N/head. A non-GitHub
	// remote simply has none, and the failure is not interesting.
	if err := w.fetchWithRetry(ctx, remote, "+refs/pull/*/head:"+PRRefNamespace+"*"); err != nil {
		log.Debug("no pull request refs on this remote", "remote", remote, "err", err)
	}
	if pulls.authoritative {
		w.dropClosedPulls(ctx, pulls)
	}
}

// fetchOpenPulls fetches exactly the heads of the open pull requests, in one
// fetch: a round trip per pull request would trade one waste for another.
func (w *Watcher) fetchOpenPulls(ctx context.Context, remote string, pulls openPulls) error {
	if len(pulls.fork) == 0 {
		return nil
	}
	numbers := slices.Sorted(maps.Keys(pulls.fork))
	refspecs := make([]string, 0, len(numbers))
	for _, n := range numbers {
		refspecs = append(refspecs, fmt.Sprintf("+refs/pull/%d/head:%s%d", n, PRRefNamespace, n))
	}
	return w.fetchWithRetry(ctx, remote, refspecs...)
}

// dropClosedPulls removes the parked heads of pull requests the API did not
// list as open. Only ever called with an authoritative answer: without one, a
// missing number means "unknown", and deleting an unknown pull request's head
// would stop it being gated.
//
// Never fatal. A leftover ref is filtered by pullDecision regardless; it only
// costs disk and a line in the log.
func (w *Watcher) dropClosedPulls(ctx context.Context, pulls openPulls) {
	refs, err := w.Git.PullRefs(ctx, w.Dir)
	if err != nil {
		w.logger().Warn("could not list parked pull request refs", "err", err)
		return
	}
	var closed []string
	for _, r := range refs {
		if n, err := pullNumber(r.Name); err == nil && !isOpen(pulls, n) {
			closed = append(closed, r.Name)
		}
	}
	if len(closed) == 0 {
		return
	}
	if err := w.Git.DropPullRefs(ctx, w.Dir, closed); err != nil {
		w.logger().Warn("could not drop the parked refs of closed pull requests", "err", err)
		return
	}
	w.logger().Debug("dropped the parked refs of closed pull requests", "count", len(closed))
}

func isOpen(pulls openPulls, number int) bool {
	_, ok := pulls.fork[number]
	return ok
}

// fetchWithRetry retries a fetch. Network flakiness on a box running a tick a
// minute is routine, and a single dropped connection should not skip a build.
func (w *Watcher) fetchWithRetry(ctx context.Context, remote string, refspecs ...string) error {
	attempts := w.FetchAttempts
	if attempts <= 0 {
		attempts = 3
	}
	r := retry.New[struct{}](retry.Config{
		MaxAttempts:   attempts,
		InitialDelay:  time.Second,
		MaxDelay:      10 * time.Second,
		Multiplier:    2,
		BackoffPolicy: retry.BackoffExponential,
		Jitter:        true,
	})
	_, err := r.Execute(ctx, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, w.Git.Fetch(ctx, w.Dir, remote, refspecs...)
	})
	return err
}

// applyBaseline drops the tags a box inherited rather than earned.
//
// The first tick of a new box records what is already there; every tick after
// that skips it. A tag is a publishing event, so without this a fresh box
// republishes every release the repository ever cut — 133 of them on one repo
// here, each pushing images and writing fresh provenance for a version that
// was signed long ago.
//
// Only tags are baselined. The branch tip and any open pull requests are
// current work, and building them on the first tick is the point of installing
// a box — it is also the only sign the operator gets that the pipeline runs at
// all.
//
// The baseline is returned, nil when the box has none, because it is also a
// watermark: dropSuperseded counts an inherited release as shipped.
func (w *Watcher) applyBaseline(ctx context.Context, jobs []Job, remote ports.RemoteRefs, authoritative, dryRun bool) ([]Job, *Baseline, error) {
	base, err := LoadBaseline(w.Dir)
	if err != nil {
		return nil, nil, err
	}
	if base == nil {
		if !ledgerIsEmpty(w.Store) {
			// An existing box has already built its tags. Writing a baseline
			// underneath it would silence one that is mid-backoff.
			return jobs, nil, nil
		}
		pulls, err := w.baselinePulls(ctx, remote, authoritative)
		if err != nil {
			return nil, nil, err
		}
		base = baselineFrom(jobs, pulls, w.now())
		if !dryRun && w.Dir != "" {
			if err := SaveBaseline(w.Dir, base); err != nil {
				return nil, nil, err
			}
		}
		if len(base.Tags) > 0 {
			w.logger().Info("baselined the tags this repository already had",
				"count", len(base.Tags),
				"why", "a new box publishes what happens next, not what already shipped")
		}
	}

	kept := jobs[:0:0]
	var skipped int
	for _, j := range jobs {
		if base.Covers(j, authoritative) {
			skipped++
			continue
		}
		kept = append(kept, j)
	}
	if skipped > 0 && base.Tags != nil {
		w.logger().Debug("skipped baselined tags", "count", skipped)
	}
	return kept, base, nil
}

// discover builds the job list from the remote's answer (#220) and, for
// which pull requests to look at, the parked refs.
func (w *Watcher) discover(ctx context.Context, remote ports.RemoteRefs, pulls openPulls) ([]Job, error) {
	jobs := make([]Job, 0, 8)

	branchJob := w.branchJob(remote)
	jobs = append(jobs, branchJob)

	if w.BranchesOnly {
		return jobs, nil
	}
	if w.Pipeline.WatchTags() {
		jobs = append(jobs, w.tagJobs(remote)...)
	}
	if w.Pipeline.WatchPullRequests() {
		prJobs, err := w.pullJobs(ctx, remote, branchJob.SHA, pulls)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, prJobs...)
	}
	return jobs, nil
}

// remote is the watched remote, defaulting as config documents.
func (w *Watcher) remote() string {
	if w.Pipeline.Watch.Remote == "" {
		return "origin"
	}
	return w.Pipeline.Watch.Remote
}

// now is the clock, injectable so a test can state what "twenty minutes later"
// means rather than sleep through it.
func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// runScheduled fires the scheduled tasks that are due.
//
// Never fatal to the tick. A remediation job that cannot run is a problem, but
// stopping the watcher from discovering and building commits because of it
// would turn a broken errand into a stopped pipeline.
//
// The tasks take a place in the machine's line, behind every build
// (ports.PriorityBackground), and run holding a build slot, as a build does:
// a nightly full build or scan used to compete with whatever held the slot
// (#196). A machine that has no slot for them within the wait, or that this
// tick already found busy, defers them to the next tick, keeping their place;
// they are marked as fired only once they start.
func (w *Watcher) runScheduled(ctx context.Context, remote ports.RemoteRefs, busy bool) {
	log := w.logger()
	if w.Schedule == nil {
		return
	}
	due := w.Pipeline.TasksFor(config.ScheduleEvent)
	if len(due) == 0 {
		return
	}

	var fire []config.NamedTask
	for _, nt := range due {
		ready, err := w.Schedule.DueAt(nt.Name, nt.Task.Every.Std(), w.now())
		if err != nil {
			log.Warn("could not read schedule state", "task", nt.Name, "err", err)
			continue
		}
		if ready {
			fire = append(fire, nt)
		}
	}
	if len(fire) == 0 {
		return
	}

	head := w.branchJob(remote)
	entry := w.scheduleEntry(ctx, head)
	if busy {
		if _, err := w.gate().Reserve(ctx, entry); err != nil {
			log.Debug("could not keep the scheduled tasks' place in line", "err", err)
		}
		log.Info("deferring scheduled tasks to the next tick: the machine is busy", "count", len(fire))
		return
	}
	slot, err := w.gate().Admit(ctx, entry, "scheduled", len(fire))
	switch {
	case errors.Is(err, ports.ErrNoBuildSlot), errors.Is(err, ports.ErrMachineLoaded), errors.Is(err, ports.ErrSuperseded):
		log.Info("deferring scheduled tasks to the next tick", "count", len(fire), "busy", err)
		return
	case err != nil:
		log.Warn("scheduled tasks not admitted", "err", err)
		return
	}
	defer func() { _ = slot.Release() }()

	// Marked as fired before running, not after. A task that takes down the
	// process would otherwise re-fire on every restart until it stopped doing
	// so — a loop with an audience, for anything that opens a pull request.
	for _, nt := range fire {
		if err := w.Schedule.Fired(nt.Name, w.now()); err != nil {
			log.Warn("could not record schedule state; skipping to avoid a repeat loop",
				"task", nt.Name, "err", err)
			return
		}
	}

	log.Info("running scheduled tasks", "count", len(fire), "sha", run.ShortSHA(head.SHA))
	if _, err := w.Engine.RunScheduled(ctx, engine.Request{
		Slot: slot,
		Dir:  w.Dir, SHA: head.SHA, Ref: head.Ref, Repo: w.Repo, Pipeline: w.Pipeline,
		Output: w.Output,
	}, fire); err != nil {
		log.Error("scheduled tasks failed", "err", err)
	}
}

// scheduleRef keys a box's scheduled tasks' place in the machine's line.
const scheduleRef = "refs/kiln/schedule"

// scheduleEntry is the scheduled tasks' place in line: one per repository,
// behind every build, for the head this tick fetched.
func (w *Watcher) scheduleEntry(ctx context.Context, head Job) ports.QueueEntry {
	e := w.queueEntry(ctx, head)
	e.Holder = "kiln watch " + w.Dir + " scheduled tasks"
	e.Ref = scheduleRef
	e.Priority = ports.PriorityBackground
	return e
}

// branch is the watched branch's name.
func (w *Watcher) branch() string {
	if w.Pipeline.Watch.Ref == "" {
		return "main"
	}
	return w.Pipeline.Watch.Ref
}

// askRemote is the tick's one question to the remote: the branch, and the
// tags and pull request heads a box that builds them needs.
func (w *Watcher) askRemote(ctx context.Context) (ports.RemoteRefs, error) {
	// A box that keeps tags off still lists them when its pipeline does
	// something on a tag, to say which wait (#373); it fetches none.
	tags := !w.BranchesOnly && (w.Pipeline.WatchTags() || w.tellsOfTags())
	pulls := !w.BranchesOnly
	refs, err := w.Git.RemoteRefs(ctx, w.Dir, w.remote(), w.branch(), tags, pulls)
	if err != nil {
		return ports.RemoteRefs{}, fmt.Errorf("watch: resolve %s/%s: %w", w.remote(), w.branch(), err)
	}
	return refs, nil
}

func (w *Watcher) branchJob(remote ports.RemoteRefs) Job {
	return Job{
		SHA:   remote.Head,
		Ref:   "refs/heads/" + w.branch(),
		Event: isolation.EventPush,
		Label: w.branch(),
	}
}

// tagJobs lists tags, peeling annotated ones to the commit they point at. An
// annotated tag's own object id is not something a worktree can check out and
// not something a warden note is bound to.
func (w *Watcher) tagJobs(remote ports.RemoteRefs) []Job {
	jobs := make([]Job, 0, len(remote.Tags))
	for _, t := range remote.Tags {
		jobs = append(jobs, Job{
			SHA:   t.SHA,
			Ref:   t.Name,
			Event: isolation.EventTag,
			Label: strings.TrimPrefix(t.Name, "refs/tags/"),
		})
	}
	return jobs
}

// baselinePulls lists every pull request head the repository has, whatever its
// state. This is deliberately unfiltered: the baseline has to record what a
// repository already had, not the subset a token happened to say was open.
//
// With an authoritative answer only the open heads were fetched, so the
// parked refs no longer hold the closed ones — and the closed ones are exactly
// what the baseline exists to remember for the day the token stops answering.
// The remote still has them, and listing them costs no objects. Without one,
// the wildcard just parked everything, as it always has.
func (w *Watcher) baselinePulls(ctx context.Context, remote ports.RemoteRefs, authoritative bool) (map[string]string, error) {
	refs := remote.Pulls
	if !authoritative {
		var err error
		if refs, err = w.Git.PullRefs(ctx, w.Dir); err != nil {
			return nil, fmt.Errorf("watch: list pull request refs: %w", err)
		}
	}
	out := make(map[string]string, len(refs))
	for _, r := range refs {
		out[r.Name] = r.SHA
	}
	return out, nil
}

// pullJobs turns the fetched pull request heads into jobs.
//
// Fork status is the security-critical field here. With a token, it comes from
// the API. Without one, every pull request is treated as a fork — the only
// safe reading of "I cannot tell", since the alternative hands an unknown
// author the operator's credentials.
//
// The parked heads say which pull requests to look at; the commit each job
// builds is the remote's refs/pull/N/head, asked now. A parked ref is in the
// shared clone, where an untrusted run can point a same-repository pull
// request's at a fork's commit and have it built without the fork's approval
// (#220).
func (w *Watcher) pullJobs(ctx context.Context, remote ports.RemoteRefs, branchTip string, pulls openPulls) ([]Job, error) {
	refs, err := w.Git.PullRefs(ctx, w.Dir)
	if err != nil {
		return nil, fmt.Errorf("watch: list pull request refs: %w", err)
	}
	onRemote := make(map[string]string, len(remote.Pulls))
	for _, r := range remote.Pulls {
		onRemote[r.Name] = r.SHA
	}

	open, authoritative := pulls.fork, pulls.authoritative
	log := w.logger()

	var jobs []Job
	var closed, held int
	for _, r := range refs {
		number, convErr := pullNumber(r.Name)
		if convErr != nil {
			log.Debug("skipping unparsable pull ref", "ref", r.Name)
			continue
		}
		sha, ok := onRemote[r.Name]
		if !ok {
			log.Debug("skipping a parked pull ref the remote no longer has", "ref", r.Name)
			continue
		}
		if sha != r.SHA {
			log.Warn("a parked pull request head differs from the remote's; building the remote's",
				"ref", r.Name, "parked", r.SHA, "remote", sha)
		}

		fork, build := pullDecision(number, open, authoritative, func() bool {
			return w.mergedIntoBranch(ctx, sha, branchTip)
		})
		if !build {
			closed++
			continue
		}
		if fork && !w.admitFork(ctx, number, sha) {
			held++
			continue
		}
		jobs = append(jobs, Job{
			SHA:   sha,
			Ref:   fmt.Sprintf("refs/pull/%d/head", number),
			Event: isolation.EventPullRequest,
			Fork:  fork,
			Label: fmt.Sprintf("PR #%d", number),
		})
	}
	if held > 0 {
		log.Info("holding fork pull requests until a maintainer approves their head",
			"count", held, "watch.forks", w.Pipeline.ForkAdmission(),
			"how", "approve the pull request on GitHub; a new push needs a new approval")
	}
	// Said out loud: a box that quietly builds nothing looks identical to a
	// box that is broken, and "why is my pull request not being gated" is the
	// question this number answers.
	if closed > 0 {
		log.Info("skipped closed pull requests",
			"count", closed, "built", len(jobs),
			"why", "refs/pull/N/head outlives the pull request it belonged to")
	}
	return jobs, nil
}

// pullDecision says whether a discovered pull ref should be built, and whether
// it must be treated as a fork.
//
// GitHub keeps refs/pull/N/head forever, for every pull request ever opened, so
// the refs on a remote are the repository's whole history of them — 390 against
// 2 still open, on one repo here. Building them all re-gates that history on a
// box's first tick and posts a status on every long-merged commit.
//
// merged is a thunk because it costs a git call: it is only consulted when
// there is no authoritative answer to be had.
func pullDecision(number int, open map[int]bool, authoritative bool, merged func() bool) (fork, build bool) {
	fork, isOpen := open[number]
	switch {
	case isOpen:
		// The API listed it: build it, with the fork-ness it reported.
		return fork, true
	case authoritative:
		// The API answered and this number is not in it — closed or merged.
		return false, false
	case merged():
		// No authoritative list, but the head is already contained in the
		// watched branch, so it has certainly been merged.
		return false, false
	default:
		// Unknown and unmerged: build it, failing closed as a fork. The
		// alternative hands an unknown author the operator's credentials.
		return true, true
	}
}

// admitFork decides whether a fork's head runs on this box at all (ADR 0006).
//
// A fork's code runs as the operator's user; isolation withholds secrets from
// its environment, not the box's files from its reach. So under the default,
// approved, a fork is built only once a maintainer approved that exact
// commit. Anything that cannot say so (no approval support, no token, an API
// error) is a no: an unanswered question does not admit a stranger's code.
func (w *Watcher) admitFork(ctx context.Context, number int, sha string) bool {
	switch w.Pipeline.ForkAdmission() {
	case config.ForksAll:
		return true
	case config.ForksOff:
		return false
	}
	approver, ok := w.Forge.(ForkApprover)
	if w.Forge == nil || !ok || !w.Forge.Enabled() {
		return false
	}
	approved, err := approver.ForkApproved(ctx, number, sha)
	if err != nil {
		w.logger().Warn("could not check a fork's approval: not building it", "pr", number, "err", err)
		return false
	}
	return approved
}

// openPulls is GitHub's answer to "which pull requests are open", asked once
// per tick and used three times: to choose what to fetch, to drop what is
// closed, and to say which of what is left comes from a fork.
type openPulls struct {
	// fork maps each OPEN pull request's number to its fork-ness.
	fork map[int]bool
	// authoritative means the API answered: a number missing from fork is
	// then known to be closed, rather than merely unknown.
	authoritative bool
}

// askForge asks the forge, or reports that it cannot be asked. The zero value
// — unknown — is what a tick that does not look at pull requests gets: `kiln
// poll` is the subset of watch that needs no token, and must not warn about
// lacking one.
func (w *Watcher) askForge(ctx context.Context) openPulls {
	if w.BranchesOnly || !w.Pipeline.WatchPullRequests() {
		return openPulls{}
	}
	if w.Forge == nil || !w.Forge.Enabled() {
		w.logger().Warn("no github token: treating every pull request as a fork",
			"effect", "no secrets, no publish, no provenance skip on any PR")
		return openPulls{}
	}
	pulls, err := w.Forge.ListOpenPulls(ctx)
	if err != nil {
		w.logger().Warn("could not list pull requests: treating every one as a fork", "err", err)
		return openPulls{}
	}
	out := make(map[int]bool, len(pulls))
	for _, p := range pulls {
		out[p.Number] = p.Fork
	}
	return openPulls{fork: out, authoritative: true}
}

// mergedIntoBranch reports that a pull request head is already contained in the
// watched branch.
//
// The fallback for a box with no token: a head that is an ancestor of the
// branch has been merged, whatever the API would have said. It costs one
// merge-base per ref and no network.
func (w *Watcher) mergedIntoBranch(ctx context.Context, sha, branchTip string) bool {
	if sha == "" || branchTip == "" {
		return false
	}
	contained, err := w.Git.Contains(ctx, w.Dir, sha, branchTip)
	return err == nil && contained
}

func (w *Watcher) logger() ports.Logger {
	if w.Log == nil {
		return ports.DiscardLogger()
	}
	return w.Log
}

// pullNumber reads N out of refs/pull/N/head.
func pullNumber(ref string) (int, error) {
	var n int
	_, err := fmt.Sscanf(ref, "refs/pull/%d/head", &n)
	return n, err
}
