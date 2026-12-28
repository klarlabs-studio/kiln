// Package engine orchestrates one run.
//
// Every surface — CLI, MCP, HTTP, webhook — reduces to a Request and calls
// Execute. There is exactly one implementation of the phase sequence, so a run
// triggered by an agent and a run triggered by cron cannot diverge.
//
// The engine's central rule: the *caller states intent, the policy decides*.
// A caller can ask for a publish on a fork pull request; it will not get one.
// That inversion is deliberate — every new surface added later inherits the
// isolation guarantees for free, because it cannot express a way around them.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/pathglob"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// Request is what a surface asks for.
type Request struct {
	// ownPlan: the commit's own plan governs this run, as pipelineFor
	// established. Only then may a re-attested note stand in.
	ownPlan bool
	// Slot is the build slot the run was admitted with. One admitted with
	// the publish lock gives it back when the start checks end
	// (ports.StartChecks); nil, or a slot without it, has none to give.
	Slot ports.BuildSlot
	// SHA is the commit to build. Already resolved: the engine does not read
	// git refs, so "HEAD" must be turned into an object id before it gets here.
	SHA string
	// ReplaceUnproven names the images of a tag's release the operator at
	// the keyboard lets this run rebuild when it finds them half published
	// (#374), each as image@digest: the exact digest its tags name, as the
	// refusal said. Set only by kiln run's flag; never read from a setting,
	// the plan or the clone, and nothing a box runs by itself sets it.
	ReplaceUnproven []string
	// Event and Fork are the isolation inputs.
	Event isolation.Event
	Fork  bool
	// Ref is the ref the commit was discovered on, e.g. refs/heads/main or
	// refs/tags/v1.2.0. It decides the semver tag and scopes the watch
	// already-built check.
	Ref string
	// Repo is owner/name, for the ledger.
	Repo string
	// Dir is the repository to work in.
	Dir string
	// Pipeline is the loaded `.kiln.yaml`.
	Pipeline config.Pipeline
	// Output, when set, streams subprocess output to a terminal.
	Output io.Writer
	// ServiceEnv is the addresses of the running service containers, exported
	// to the gate and to tasks. Set by the engine, not by callers.
	ServiceEnv []string
	// Queued is how long the request waited for a build slot and the
	// machine's load before it reached the engine, for the run's Timing.
	Queued time.Duration
	// Discovered is when the caller first found this commit of this ref
	// eligible to build, across deferrals; zero when it does not know (#192).
	Discovered time.Time
	// Admitted says the machine's admission let the request in; LoadWait and
	// SlotWait then split Queued by what it waited for (#192).
	Admitted           bool
	LoadWait, SlotWait time.Duration
	// ByHand marks a run asked for directly (kiln run, kiln_run), not by a
	// watch's retry policy; the run records it as its trigger (#192).
	ByHand bool
	// Retry is the operator's retry request this run answers (kiln retry,
	// ADR 0018). It changes only that the gate runs: no provenance skip,
	// no reuse. Every isolation rule applies as to any run.
	Retry *run.RetryRequest
	// Slotless asks for a run without a build slot (#398): a same-repository
	// pull request whose own trusted note stands in for its gate, with
	// nothing else routed for it. Anything else returns ErrNeedsSlot before
	// the run is recorded or a check is posted.
	Slotless bool
	// decided is the slotless run's skip, decided before it was recorded:
	// the gate's verdict, never asked again.
	decided *ownNote
}

// requestedGate is the provenance verdict of a run the operator asked for
// (ADR 0018): the gate runs, whatever proof exists.
func requestedGate(asked *run.RetryRequest) ports.ProvenanceResult {
	return ports.ProvenanceResult{Decision: ports.DecisionReprove,
		Reason: "the operator's retry request runs the gate (" + asked.ID + ")"}
}

// recordPhases writes the gate's phases into t, to the millisecond (#192).
// A phase that did not run stays empty rather than reading as instant.
func recordPhases(t *run.Timing, p ports.ProvePhases) {
	for _, ph := range []struct {
		to *string
		d  time.Duration
	}{
		{&t.Checkout, p.Checkout}, {&t.Materialize, p.Materialize}, {&t.Setup, p.Setup},
		{&t.Warden, p.Warden}, {&t.Cleanup, p.Cleanup},
	} {
		if ph.d > 0 {
			*ph.to = ph.d.Round(time.Millisecond).String()
		}
	}
	// warden's own timing of the steps, as the prover accepted it (#192).
	t.Steps, t.Batches, t.StepsUntrusted = p.Steps, p.Batches, p.StepsUntrusted && len(p.Steps) > 0
	if len(p.Steps) > 0 {
		t.StepsGate = p.StepsGate
	}
	// The kernel's figure for the gate's largest process (#192).
	t.PeakRSS, t.PeakRSSUntrusted = p.PeakRSS, p.PeakRSSUntrusted && p.PeakRSS > 0
}

// triggerOf is why this run of req ran, from the ledger's earlier attempts
// of the commit on its ref, and which attempt it is (#192). inputs is this
// run's fingerprint, against which a failure the commit caused is judged.
func (e *Engine) triggerOf(req Request, inputs string) (run.Trigger, int) {
	var earlier []*run.Run
	if e.Store != nil {
		if runs, err := e.Store.List(); err == nil {
			for _, r := range runs {
				if r != nil && r.SHA == req.SHA && r.Ref == req.Ref && r.Phase.Terminal() {
					earlier = append(earlier, r)
				}
			}
		}
	}
	attempt := len(earlier) + 1
	if req.Retry != nil {
		return run.TriggerRequested, attempt
	}
	if req.ByHand {
		return run.TriggerByHand, attempt
	}
	if len(earlier) == 0 {
		return run.TriggerFirst, attempt
	}
	last := earlier[0]
	for _, r := range earlier[1:] {
		if finished(r).After(finished(last)) {
			last = r
		}
	}
	if last.Phase == run.PhaseSucceeded {
		return run.TriggerAgain, attempt
	}
	switch last.Cause {
	case run.CauseCommit:
		if last.Inputs != "" && last.Inputs != inputs {
			return run.TriggerInputsChanged, attempt
		}
		return run.TriggerRetryCommit, attempt
	case run.CauseEnvironment:
		return run.TriggerRetryEnvironment, attempt
	case run.CauseProvenance:
		return run.TriggerRetryProvenance, attempt
	case run.CauseSuperseded:
		return run.TriggerAfterSuperseded, attempt
	default:
		return run.TriggerRetry, attempt
	}
}

// SourceAttester produces the source gate's own attestation for a commit.
//
// Separate from Verifier because they answer different questions and a
// deployment may want one without the other: Verifier decides whether kiln can
// skip re-proving, this carries warden's verdict to whoever ends up holding
// the artifact.
type SourceAttester interface {
	// SourceAttestation makes the summary of note, the exact note object
	// the run stands on, for the commit sha reached by ref.
	SourceAttestation(ctx context.Context, repoDir, sha, ref, note string) (ports.SourceSummary, error)
}

// Engine runs the phase sequence.
type Engine struct {
	Prover ports.Prover
	// Publisher builds images; ReleasePublisher builds binary releases. Two
	// fields rather than a registry because there are two kinds, and a map
	// would be indirection without a second caller to justify it.
	Publisher        ports.Publisher
	ReleasePublisher ports.Publisher
	// PlanCheck checks every artifact a run publishes before the first is
	// published (#374). Nil checks nothing.
	PlanCheck ports.PlanCheck
	// Release reads what a tag's release already published, so one that
	// stopped halfway is completed without moving a published digest
	// (#374). Nil publishes every image, as before.
	Release    ports.ReleaseCheck
	Provenance ports.ProvenanceVerifier
	// TreeProofs is the proof key `tree`, set only on a box whose operator
	// set KILN_PROOF_KEY=tree (#191). Nil, the default, keys every proof by
	// its commit, as before.
	TreeProofs ports.TreeProofs
	// EquivalentProofs is the proof key `equivalent`, set only on a box
	// whose operator listed it in KILN_PROOF_KEY (#208, ADR 0016): a
	// trusted proof of a merge result stands for the update-branch commit
	// with the same tree and parents. Nil, the default, never lends one.
	EquivalentProofs ports.EquivalentProofs
	// SameTree is ADR 0021's check, counted dry (KILN_SAME_TREE): nil on a
	// box that doesn't count. It never changes what a run does.
	SameTree ports.SameTreeProofs
	// Republisher publishes a note the box holds with kiln's own git and
	// token: the one warden wrote in this run when warden's push failed
	// (#193), and one an earlier run left, for Republish (#188). Nil leaves
	// a publication failure to fail the run, and every retry runs the gate.
	Republisher ports.NoteRepublisher
	// Changes answers what a commit changed since an earlier one, for a
	// task with paths (#400). Nil runs every such task.
	Changes ports.ChangedPaths
	// Adopter brings the pinned remote's note in before a trusted skip
	// reads the box's (#384). Nil reads only the box's.
	Adopter ports.NoteAdopter
	// NoteVerifier verifies one exact note object. Without it kiln neither
	// pushes a gate's note itself nor accepts another note on the remote.
	NoteVerifier ports.NoteVerifier
	// ReattestedCompare is KILN_REATTESTED=compare: after a trusted push's
	// full gate, a re-attested note on the remote is judged and recorded
	// beside it, and never changes the run's result.
	ReattestedCompare bool
	// ReattestedAccept is KILN_REATTESTED=accept: before the gate of a
	// trusted push to the watched branch, the remote's re-attested note,
	// judged as compare judges it, stands in for the gate. Any doubt is the
	// full gate. Set with ReattestedCompare.
	ReattestedAccept bool
	// Forge is the forge's word on the watched branch for a re-attested
	// note: its tip, and whether a merge's parent carries this box's green
	// prove check. Nil, no re-attested note stands in.
	Forge ports.ForgeGate
	// Statements checks a commit's delivered statement, for a plan that
	// builds from one (ADR 0022). Nil, such a plan builds nothing.
	Statements ports.StatementChecks
	// StatementWait bounds how long a commit waits for its statement, from
	// its first attempt (KILN_STATEMENT_WAIT). Zero is DefaultStatementWait.
	StatementWait time.Duration
	// Now is the clock; nil is the machine's.
	Now func() time.Time
	// Notes confirms that a passing gate's note reached the remote. Nil skips
	// the confirmation, which is what a test that is not about it should get.
	// See ports.NotePublication.
	Notes ports.NotePublication
	// StatusConfig and Statuses look, after a gate that ran and passed,
	// for the commit status warden posts in a repository that turns it on,
	// and record what the forge shows on the run (#343). Neither changes
	// the verdict. Nil StatusConfig looks for nothing; nil Statuses, with
	// the status on, records it as unknown.
	StatusConfig ports.WardenStatusConfig
	Statuses     ports.CommitStatuses
	// DefaultBranchStatus names the context a republish's status was
	// posted under, read where warden reads it: the default branch's tip,
	// never the commit (#200, warden ADR 0015 §2.6). Nil records the
	// status as unknown.
	DefaultBranchStatus ports.DefaultBranchStatusConfig
	// StatusPublisher posts warden's own status for a republished note,
	// where the commit's warden posts one (#200, warden status publish).
	// Nil, or one that cannot, keeps such a commit's republish refused:
	// its next attempt is the gate.
	StatusPublisher ports.StatusPublisher
	// statusWait is the wait before the forge is read a second time; nil
	// waits on a timer. Tests replace it, so they never sleep.
	statusWait func(ctx context.Context, d time.Duration) error
	// SourceAttester carries warden's verification summary onto the artifact.
	// Nil publishes build provenance alone.
	SourceAttester SourceAttester
	Checks         ports.Reporter
	// Tasks runs the pipeline's automation. Nil disables tasks entirely, which
	// is what a caller that only wants prove-and-publish gets by default.
	Tasks ports.Tasks
	// Worktrees hands out the disposable checkout every phase runs in. The
	// engine used to reach through Tasks.Exec for this, which meant it could
	// not run a phase without a task runner it might not need.
	Worktrees ports.Worktrees
	// GitGuard watches the git configuration around a run without secrets
	// and keeps a trusted run from starting on what one left behind (#141).
	// Nil skips both, for tests and embedders with no shared clone.
	GitGuard ports.GitGuard
	// Refusals is where a trusted run its guards refuse says so on its
	// commit, through the forge's API only, and a run they let start ends a
	// refusal on record (#351). Nil reports nothing.
	Refusals ports.Refusals
	// ToolGuard watches the binaries on PATH the box user can write around
	// a run without secrets, and keeps a trusted run from starting while one
	// appeared or changed since (#167). Nil skips both.
	ToolGuard ports.ToolGuard
	// Sweeper stops the processes a run without secrets leaves behind
	// outside its process group, before the guards compare, and keeps a
	// trusted run from starting while one could not be proved gone (#237).
	// Nil skips it.
	Sweeper ports.ProcessSweeper
	// Containers keeps a trusted run from starting while a container can
	// write what it reads (#262). Nil skips it.
	Containers ports.ContainerGuard
	// Builders removes publishes' leftover builders at a trusted start,
	// before the container guard compares: only while the run holds the
	// publish lock (ports.StartChecks). Nil removes none.
	Builders ports.PublishBuilders
	// GitHub opens the pull requests tasks propose. Nil pushes the branch and
	// stops there, which is the right behaviour on a box with no token: the
	// work is not thrown away, it just needs a human to notice it.
	// CommitPipeline reads the pipeline a commit carries. PipelineFrom
	// decides which runs it governs. Nil runs every request under the
	// box checkout's pipeline.
	CommitPipeline ports.CommitPipeline
	// Checkout reads the box's checkout when a run starts: its pipeline,
	// its HEAD and how it stands against the watched ref (#218). Nil runs
	// the pipeline the caller loaded, and never trusts a request's ref to
	// be the watched one, since it cannot check that.
	Checkout ports.BoxCheckout
	// PipelineFrom is which runs a commit's own pipeline governs (ADR 0005,
	// ADR 0009). The zero value is the default: a trusted push to the
	// watched ref.
	PipelineFrom PipelineSource
	// KilnVersion is the build stamp recorded in provenance as the builder's
	// identity. Supplied rather than read from the binary: which build is
	// running is a fact about the process, and the composition root is what
	// knows it.
	KilnVersion string
	// Proposer opens the pull requests tasks propose. Nil pushes the branch
	// and stops there.
	Proposer ports.PullProposer
	Store    ports.Ledger
	// Pushes is the forge's record of pushes: the tree key measures a push
	// from its before (#279). Nil: from history alone.
	Pushes ports.PushHistory
	Log    ports.Logger
	// ToolVersions pins the components whose behaviour affected the result,
	// for the provenance predicate. Empty is acceptable — an unknown version
	// is better recorded as absent than guessed.
	ToolVersions map[string]string
	// Services starts the containers a gate needs beside it. Nil disables
	// them, which is what a pipeline with no services: block gets anyway.
	Services ports.Services
	// KeepRoot is where retained task output is written, normally the .kiln
	// directory beside the ledger. Empty disables retention.
	KeepRoot string
	// KeepRuns bounds how many runs of retained output survive. Zero uses the
	// default; a box that keeps every artifact forever fills its disk, and the
	// first symptom is an unrelated build failing.
	KeepRuns int
	// PhaseTimeout bounds each phase separately. Zero means unbounded.
	//
	// Per phase rather than per run, because the phases fail differently: a
	// gate that hangs and a registry that stops answering mid-push are
	// separate incidents, and one budget covering both would let a slow gate
	// eat the publish's headroom.
	PhaseTimeout time.Duration
	// Load reads the machine's load while a gate runs. Nil, or a zero
	// OversubscribedAt, leaves every gate failure the commit's.
	Load ports.MachineLoad
	// OversubscribedAt is the load per core at or above which a gate
	// rejection is inconclusive: the box's failure, retried, rather than the
	// commit's (ports.ErrOversubscribed).
	OversubscribedAt float64
	// LoadSample is how often the load is read during a gate. Zero uses
	// DefaultLoadSample.
	LoadSample time.Duration
	// GateCPU reads the CPU the gate's own process tree used, which tells a
	// gate that oversubscribes the machine by itself from one that ran beside
	// other work (#211). Nil leaves every inconclusive gate retried.
	GateCPU ports.GateCPU
}

// New builds an engine, defaulting the optional collaborators so a caller that
// only wires the essentials still gets a working, silent engine.
func New(e Engine) *Engine {
	if e.Checks == nil {
		e.Checks = ports.NoopReporter{}
	}
	if e.Log == nil {
		e.Log = ports.DiscardLogger()
	}
	if e.Provenance == nil {
		e.Provenance = ports.AlwaysProvenance{Reason: "no provenance verifier configured"}
	}
	return &e
}

// Execute runs one request to completion.
//
// It returns the persisted run and, separately, the failure. Both are always
// meaningful: a failed run is still a record worth storing and worth showing,
// so callers should read the *Run even when err is non-nil.
func (e *Engine) Execute(ctx context.Context, req Request) (*run.Run, error) {
	r := run.New(req.SHA, req.Ref, req.Event.String(), req.Fork, req.Repo)
	r.OperatorReplaceUnproven = slices.Clone(req.ReplaceUnproven)
	log := e.Log.With("run", r.ID, "sha", run.ShortSHA(req.SHA), "event", req.Event.String())

	pipeline, source, err := e.pipelineFor(ctx, req, log)
	if err != nil {
		if req.Slotless {
			return nil, needsSlot(run.WithoutOutput(err))
		}
		return e.failed(r, err, log)
	}
	r.Pipeline = source
	req.Pipeline, req.ownPlan = pipeline, ownPlan(source, req.SHA)
	r.Inputs = e.Inputs(req.Pipeline)
	if req.Queued > 0 {
		r.Timing = &run.Timing{Queue: req.Queued.Round(time.Second).String()}
	}
	if !req.Discovered.IsZero() {
		timing(r).Discovered = req.Discovered.UTC().Format(time.RFC3339)
	}
	if req.Admitted {
		timing(r).LoadWait = req.LoadWait.Round(time.Millisecond).String()
		timing(r).SlotWait = req.SlotWait.Round(time.Millisecond).String()
	}

	r.Trigger, r.Attempt = e.triggerOf(req, r.Inputs)
	r.Retry = req.Retry

	if err := validate(req); err != nil {
		if req.Slotless {
			return nil, needsSlot(err.Error())
		}
		return e.failed(r, err, log)
	}

	r.Phase = run.PhaseIsolating
	policy := isolation.For(req.Event, req.Fork)
	if req.Slotless {
		decided, err := e.slotlessStart(ctx, req, policy, log)
		if err != nil {
			return nil, err
		}
		req.decided = decided
	}
	log.Info("run started",
		"ref", req.Ref, "fork", req.Fork,
		"secrets", policy.Secrets, "may_publish", policy.Publish, "may_skip", policy.Skip)
	e.persist(r, log)

	if err := e.guarded(ctx, req, r, policy, log); err != nil {
		return e.failed(r, err, log)
	}

	r.Succeed()
	e.persist(r, log)
	log.Info("run succeeded",
		"skipped_prove", r.Skipped, "digest", r.Digest, "duration", r.Duration().String())
	return r, nil
}

// guarded runs the phases inside the git guard (#141) and the tool guard
// (#167). A trusted run first makes sure no untrusted run left git
// configuration or a binary behind it would execute; an untrusted run is
// watched, and whatever it changed fails it, gate verdict or not. Changed
// git configuration is put back; a binary cannot be, so trusted runs keep
// refusing until the operator has looked.
func (e *Engine) guarded(ctx context.Context, req Request, r *run.Run, policy isolation.Policy, log ports.Logger) error {
	if policy.Secrets {
		err := e.trustedMayStart(ctx, req.Dir, req.Slot, log)
		endStartChecks(req.Slot)
		if err != nil {
			e.tellRefusal(ctx, req, err, log)
			return err
		}
		e.mayRun(log)
		return e.phases(ctx, req, r, policy, log)
	}
	endStartChecks(req.Slot)
	sweep, err := e.beginSweep(ctx, req, log)
	if err != nil {
		return err
	}
	var tools ports.ToolWatch
	if e.ToolGuard != nil {
		w, err := e.ToolGuard.Watch(ctx, req.Dir, r.ID, req.Fork)
		if err != nil {
			return err
		}
		tools = w
	}
	var git ports.GitWatch
	if e.GitGuard != nil {
		w, err := e.GitGuard.Watch(ctx, req.Dir)
		if err != nil {
			return err
		}
		git = w
	}
	runErr := e.phases(ctx, req, r, policy, log)

	var tampered, finishErrs []error
	// Before the guards compare: a process the run left outside its group
	// could otherwise write after they did (#237). The guards still compare
	// when the sweep fails, and restore what was changed so far.
	if sweep != nil {
		if err := sweep.Finish(context.WithoutCancel(ctx)); err != nil {
			log.Error("an untrusted run left processes behind that kiln could not stop; "+
				"trusted runs refuse until a sweep proves them gone", "err", err)
			tampered = append(tampered, fmt.Errorf("%w: %w", ports.ErrRunLeftovers, err))
		}
	}
	if git != nil {
		changed, err := git.Finish()
		finishErrs = append(finishErrs, err)
		if len(changed) > 0 {
			log.Error("an untrusted run changed the git configuration a trusted run reads; restored",
				"files", changed)
			tampered = append(tampered,
				fmt.Errorf("%w: %s (restored)", ports.ErrGitTampered, strings.Join(changed, ", ")))
		}
	}
	if tools != nil {
		// Not cancelled with the run: a cancelled run must still finish
		// its watch. The guard bounds its own checks.
		planted, err := tools.Finish(context.WithoutCancel(ctx), outcomeOf(ctx, runErr))
		finishErrs = append(finishErrs, err)
		if len(planted) > 0 {
			log.Error("an untrusted run planted or changed a binary on PATH that a trusted run would execute; "+
				"trusted runs refuse until it is reviewed", "files", planted)
			tampered = append(tampered, fmt.Errorf("%w: %s (not restored: kiln keeps no copy of a binary; "+
				"trusted runs refuse to start until it is reviewed)", ports.ErrToolTampered, strings.Join(planted, ", ")))
		}
	}
	if len(tampered) > 0 {
		return errors.Join(tampered...)
	}
	if runErr != nil {
		return runErr
	}
	return errors.Join(finishErrs...)
}

// outcomeOf is how a watched run ended, as the tool guard records it: a fixed
// label, never the run's error text (#56, #179). A gate the machine made
// inconclusive is recorded as that, not as the commit's failure.
func outcomeOf(ctx context.Context, err error) ports.RunOutcome {
	switch {
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		return ports.OutcomeCancelled
	case errors.Is(err, ports.ErrOversubscribed):
		return ports.OutcomeOversubscribed
	case errors.Is(err, ports.ErrHostFailed):
		return ports.OutcomeHostFailed
	case err != nil:
		return ports.OutcomeFailed
	default:
		return ports.OutcomeSucceeded
	}
}

// beginSweep starts the sweep of a run without secrets (#237). A box that
// cannot sweep runs as before, and says so.
func (e *Engine) beginSweep(ctx context.Context, req Request, log ports.Logger) (ports.RunSweep, error) {
	if e.Sweeper == nil {
		return nil, nil
	}
	sweep, err := e.Sweeper.Begin(ctx, req.Dir)
	if errors.Is(err, ports.ErrSweepUnavailable) {
		log.Warn("processes this untrusted run leaves outside its process group are not swept",
			"why", err.Error(), "fix", "run the box as its own user (kiln box install --user, ADR 0015)")
		return nil, nil
	}
	return sweep, err
}

// tellRefusal says on the commit that a guard refused its trusted run, when
// err is such a refusal (#351). Best effort: the run fails on err either way.
// The forge is told on a context that outlives the run's, like a check's
// completion.
func (e *Engine) tellRefusal(ctx context.Context, req Request, err error, log ports.Logger) {
	refusal, ok := ports.RefusalOf(err)
	if e.Refusals == nil || !ok {
		return
	}
	// Only a commit this run would have proven, and that waits on the box:
	// a trusted rerun of a commit the box already built must not turn its
	// green check red for good. This run is in the ledger, but not yet as a
	// failure, so it does not count as one.
	if !req.Pipeline.Wants(req.Event.String(), config.StepProve) {
		return
	}
	waits, lerr := AwaitsTheBox(e.Store, req.SHA, req.Ref)
	if lerr != nil {
		log.Warn("not saying on the forge that this box refuses to build: the ledger could not be read", "err", lerr)
		return
	}
	if !waits {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), completeTimeout)
	defer cancel()
	if err := e.Refusals.Refused(ctx, req.SHA, refusal); err != nil {
		log.Warn("could not say on the forge that this box refuses to build", "refusal", refusal.Kind, "err", err)
	}
}

// mayRun ends a refusal on record: the guards let a trusted run start.
func (e *Engine) mayRun(log ports.Logger) {
	if e.Refusals == nil {
		return
	}
	if err := e.Refusals.MayRun(); err != nil {
		log.Warn("could not end the box's refusal record", "err", err)
	}
}

// trustedMayStart refuses a run with secrets while an untrusted run's
// leftovers would reach it: a process it left running (#237), a container
// that can write what it reads (#262), a binary on PATH (#167) or git
// configuration (#141).
//
// A run holding the publish lock (slot) first removes what publishes left
// on the engine: no publish is live while it holds the lock, and a leftover
// builder's container is one the guard would refuse.
func (e *Engine) trustedMayStart(ctx context.Context, dir string, slot ports.BuildSlot, log ports.Logger) error {
	if e.Sweeper != nil {
		if err := e.Sweeper.Clean(ctx, dir); err != nil {
			return err
		}
	}
	// The tools first: the container guard runs docker, which must be the
	// binary the tool guard verified.
	if e.ToolGuard != nil {
		if err := e.ToolGuard.Verify(ctx); err != nil {
			return err
		}
	}
	// A container can still write after the guards compared: it goes
	// before the git guard, so that compares what it can no longer change
	// (#262). One that can write PATH refuses here, so the tools the tool
	// guard verified stay as verified.
	if e.Builders != nil && holdsPublishLock(slot) {
		if err := e.Builders.RemoveAll(ctx); err != nil {
			// What is still there, the guard below refuses.
			log.Warn("could not remove what earlier publishes left on the docker engine", "err", err)
		}
	}
	if e.Containers != nil {
		if err := e.Containers.Clean(ctx, dir); err != nil {
			return err
		}
	}
	if e.GitGuard != nil {
		return e.GitGuard.Clean(ctx, dir)
	}
	return nil
}

// phases are a run's work once its policy is set: services, prove,
// publish and tasks.
func (e *Engine) phases(ctx context.Context, req Request, r *run.Run, policy isolation.Policy, log ports.Logger) error {
	// Services come up before the gate and go down after the tasks, whatever
	// happened in between. The gate is the thing that usually needs them —
	// a test suite talking to postgres — so starting them after it would
	// serve nobody.
	services, err := e.startServices(ctx, req, r, log)
	if err != nil {
		return err
	}
	defer services.Stop()

	req.ServiceEnv = services.Env()

	gate, err := e.doProve(ctx, req, r, policy, log)
	if err != nil {
		return err
	}

	if err := e.doPublish(ctx, req, r, policy, gate, log); err != nil {
		return err
	}

	// Tasks run last, after the artifact exists. Most of them are about a
	// build that happened — uploading its scan, announcing its release — and
	// the ones that are not lose nothing by waiting. Running them before
	// publish would also mean an automation failure could stop an artifact
	// that was otherwise ready to ship.
	if err := e.doTasks(ctx, req, r, policy, log); err != nil {
		return err
	}
	return nil
}

// failed records a run's failure and whose fault it was, so the next watch
// tick knows whether trying again can help.
func (e *Engine) failed(r *run.Run, err error, log ports.Logger) (*run.Run, error) {
	r.Fail(err)
	r.Cause = causeOf(err)
	e.persist(r, log)
	return r, err
}

// ErrPhaseTimeout reports a phase that ran out of time.
//
// Distinct from a phase that failed, because the responses differ: a failing
// gate means fix the code, a timing-out one means look at the machine. A run
// that reported both the same way would send an operator to the wrong place.
var ErrPhaseTimeout = errors.New("phase timed out")

// withPhaseTimeout bounds one phase.
func (e *Engine) withPhaseTimeout(ctx context.Context, phase string, fn func(context.Context) error) error {
	if e.PhaseTimeout <= 0 {
		return fn(ctx)
	}

	phaseCtx, cancel := context.WithTimeout(ctx, e.PhaseTimeout)
	defer cancel()

	err := fn(phaseCtx)
	// The caller's own cancellation — Ctrl-C, a daemon shutdown — is not a
	// timeout and must not be reported as one.
	if errors.Is(phaseCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("%w: %s exceeded %s (raise KILN_PHASE_TIMEOUT, or find what is hanging): %w",
			ErrPhaseTimeout, phase, e.PhaseTimeout, err)
	}
	return err
}

func validate(req Request) error {
	if strings.TrimSpace(req.SHA) == "" {
		return errors.New("engine: no commit to build")
	}
	if !req.Event.Valid() {
		return fmt.Errorf("engine: unknown event %q (want pull_request, push or tag)", req.Event)
	}
	if strings.TrimSpace(req.Dir) == "" {
		return errors.New("engine: no repository directory")
	}
	return forkClaim(req)
}

// forkClaim refuses a push or a tag claimed as a fork. A fork is a head kiln
// does not trust; a push or a tag is granted the box's secrets, publish and
// the provenance skip (isolation.For). Together they meant a run with
// secrets whose skip went unconfirmed (review of #240, S1). A fork's commit
// is built as a pull request.
func forkClaim(req Request) error {
	if req.Fork && req.Event != isolation.EventPullRequest {
		return fmt.Errorf("engine: a %s run cannot be a fork: a fork's head is untrusted, and a %s "+
			"gets secrets and publishes; build it as a pull_request", req.Event, req.Event)
	}
	return nil
}

// doProve gates the commit, or establishes that a trusted note already did.
//
// It returns the provenance verdict as well as the error, because the publish
// phase has to state in the attestation whether this build ran the checks or
// inherited them — a fact only this phase knows.
func (e *Engine) doProve(
	ctx context.Context, req Request, r *run.Run, policy isolation.Policy, log ports.Logger,
) (ports.ProvenanceResult, error) {
	if !req.Pipeline.Wants(req.Event.String(), config.StepProve) {
		// A pipeline that routes an event to nothing is a pipeline that wants
		// nothing done. It is not an error, but it is worth saying out loud:
		// silence here looks identical to a broken trigger.
		log.Info("prove not routed for this event", "event", req.Event.String())
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "prove not routed for this event"}, nil
	}

	r.Phase = run.PhaseProving
	e.persist(r, log)
	if req.Pipeline.FromStatement() {
		// No check is started: a commit that waits posts none, and its
		// verdict concludes a check of its own.
		return e.proveFromStatement(ctx, req, r, policy, log)
	}
	e.report(ctx, func() error { return e.Checks.Start(ctx, ports.NameProve, req.SHA) }, log, ports.NameProve)

	// This gate's own note, besides: none from a gate in a repository of
	// its own, whose note stays there (#350).
	expectsGateNote := e.expectsPublishedNote(policy) && !e.ownRepository(policy)
	own := req.decided
	if own == nil {
		decided := e.ownNoteVerdict(ctx, req, policy, log)
		own = &decided
	}
	verdict, prior, confirmed := own.verdict, own.prior, own.confirmed
	if confirmed {
		r.ProofNote = prior.id
	}
	r.Reattested = own.reattested
	// Only when the commit's own note did not stand: the exact proof always
	// comes first, then the tree key, then the equivalent key (#208); both
	// only ever lend another commit's.
	treeRunner := ""
	if !verdict.Skip() {
		verdict, treeRunner = e.treeKey(ctx, req, policy, verdict, log)
		if !verdict.Skip() {
			verdict = e.equivalentKey(ctx, req, policy, verdict, log)
		}
		if verdict.Skip() && req.Retry != nil {
			// What a key would lend is refused too; the tree runner stays,
			// so this run's own gate records its tree-scoped proof.
			verdict = requestedGate(req.Retry)
		}
		if verdict.Skip() {
			// The proven commit's note was confirmed on the remote before
			// the reuse was allowed; this commit has none of its own.
			confirmed = true
			r.ProvenBy = verdict.ProvenCommit
		}
	}
	log.Info("provenance", "decision", string(verdict.Decision), "reason", verdict.Reason)
	if !verdict.Skip() {
		e.countSameTree(ctx, req, policy, r, log)
	}

	var err error
	switch {
	case verdict.Skip():
		r.Skipped = true
	case req.Slotless:
		// Never reached: a slotless run starts only on a skip it decided
		// before it was recorded. Never a gate without a slot, all the same.
		err = needsSlot("its skip did not stand: " + verdict.Reason)
	default:
		load := e.watchLoad(ctx)
		cpu := e.startGateCPU()
		gateStarted := time.Now()
		var phases ports.ProvePhases
		err = e.withPhaseTimeout(ctx, "prove", func(ctx context.Context) error {
			return e.Prover.Prove(ctx, ports.ProveRequest{
				RepoDir:     req.Dir,
				SHA:         req.SHA,
				Policy:      policy,
				Nox:         req.Pipeline.Prove.Nox,
				Materialize: req.Pipeline.Prove.Materialize,
				Setup:       req.Pipeline.Prove.Setup,
				Output:      req.Output,
				ServiceEnv:  req.ServiceEnv,
				TreeRunner:  treeRunner,
				Phases:      &phases,
			})
		})
		gateTook := time.Since(gateStarted)
		timing(r).Gate = gateTook.Round(time.Second).String()
		recordPhases(timing(r), phases)
		if phases.StepsDropped != "" {
			// kiln's own words: never the document's (#192).
			log.Debug("no step timings recorded", "why", phases.StepsDropped)
		}
		reading := load.finish(e.Load)
		reading.share, reading.shareSeen = cpu.share(gateTook)
		r.Load, err = e.attributeLoad(err, reading)
		err = e.boundSelfLoad(err, r)
	}

	if errors.Is(err, ports.ErrGatePassedUnpublished) {
		// The gate passed; only the note's publication is in question, and
		// whether that matters depends on whether a note was expected on a
		// remote at all — which is exactly what the check below decides.
		log.Warn("gate passed but warden could not publish its note", "err", err)
		err = nil
	}
	if err == nil && !confirmed && expectsGateNote {
		started := time.Now()
		err = e.confirmGateNote(ctx, req, r, policy, prior, log)
		timing(r).Publication = time.Since(started).Round(time.Millisecond).String()
		// A status kiln asked warden to post for the note it pushed is
		// recorded already, under the default branch's context (#355):
		// not read again under the commit's own.
		if err == nil && r.GateStatus == "" {
			e.recordGateStatus(ctx, req, r, log)
		}
	}

	if r.Reattested == nil && !r.Skipped && e.comparesReattested(req, policy) {
		// After every full gate compare says what it would have done: on
		// a failed one, where a re-attested note would have mattered most,
		// and on a passed one whose own note replaced it on the remote.
		// This gate replaced the remote's note only when it passed and its
		// own note is the run's confirmed proof: never on a failed gate, and
		// never when another publisher's note stood.
		own := ""
		if err == nil && r.ProofNote != "" {
			if n, nerr := e.thisRunsNote(ctx, req, prior); nerr == nil && n == r.ProofNote {
				own = n
			}
		}
		r.Reattested = e.compareReattested(ctx, req, policy, prior, own, log)
	}
	conclusion, title, summary := ports.ProveSummary(r.Skipped, verdict.Reason, err)
	if r.ProvenBy != "" && err == nil {
		title = ports.ReusedProofTitle(r.ProvenBy)
	}
	posted := time.Now()
	e.report(ctx, func() error {
		return e.complete(ctx, ports.NameProve, req.SHA, conclusion, title, summary)
	}, log, ports.NameProve)
	timing(r).Status = time.Since(posted).Round(time.Millisecond).String()

	if err != nil {
		log.Error("prove failed", "err", err)
		return verdict, err
	}
	return verdict, nil
}

// ownNote is what the commit's own note says about its gate: the verdict,
// the box's note it rests on, and whether that note was confirmed on the
// remote.
type ownNote struct {
	verdict   ports.ProvenanceResult
	prior     priorNote
	confirmed bool
	// reattested is the re-attested note that stood in, under accept.
	reattested *run.ReattestedNote
}

// ownNoteVerdict asks whether the commit's own note stands in for its gate.
func (e *Engine) ownNoteVerdict(ctx context.Context, req Request, policy isolation.Policy, log ports.Logger) ownNote {
	// The box's note before warden reads or writes it: the object a skip
	// verifies, and the one a gate that writes no note of its own leaves
	// behind (#199, #206).
	expects := e.expectsPublishedNote(policy)
	var prior priorNote
	if expects {
		prior = e.readPriorNote(ctx, req)
		if e.comparesReattested(req, policy) {
			prior.remote, prior.remoteErr = e.Republisher.RemoteNote(ctx, req.Dir, remoteOf(req), req.SHA)
		}
	}
	own := e.judgeOwnNote(ctx, req, policy, expects, prior, log)
	if !own.verdict.Skip() && expects {
		accepted, ok := e.acceptReattested(ctx, req, policy, prior, log)
		if ok {
			return accepted
		}
		// Accept refused after judging: its refusal is the record.
		own.reattested = accepted.reattested
	}
	return own
}

// judgeOwnNote is ownNoteVerdict once the box's note has been read.
func (e *Engine) judgeOwnNote(
	ctx context.Context, req Request, policy isolation.Policy, expects bool, prior priorNote, log ports.Logger,
) ownNote {
	verdict := e.Provenance.Verify(ctx, req.Dir, req.SHA, policy)
	if req.Retry != nil {
		// The operator asked for the gate again (ADR 0018): no note, tree
		// or merge-result proof stands in for it.
		verdict = requestedGate(req.Retry)
	}
	// A note only this box holds is no reason to skip: nobody else can verify
	// it, and skipping keeps warden from running again to publish it and post
	// its status. Asked before the skip rather than after, so the run that
	// can fix it is this one rather than the next retry.
	confirmed := false
	if verdict.Skip() && expects {
		verdict, confirmed = e.confirmSkip(ctx, req, policy, verdict, prior, log)
	}
	return ownNote{verdict: verdict, prior: prior, confirmed: confirmed}
}

func needsSlot(why string) error { return fmt.Errorf("%w: %s", ErrNeedsSlot, why) }

// slotlessStart decides, before a slotless run is recorded, that it needs
// no build slot (#398): a same-repository pull request with only prove
// routed, whose own note stands in for the gate, confirmed on the remote,
// as a slot run would decide it, only earlier. Anything else is
// ErrNeedsSlot, and the run that takes a slot decides again from the start.
// Such a run holds no secrets, so it has no trusted start checks to pass;
// the guards still watch it once it is recorded, as any run without them.
func (e *Engine) slotlessStart(ctx context.Context, req Request, policy isolation.Policy, log ports.Logger) (*ownNote, error) {
	if why := slotlessRefusal(req, policy); why != "" {
		return nil, needsSlot(why)
	}
	// Without a note of its own, on the box or brought in from the remote,
	// nothing can be confirmed: given back before warden verifies anything,
	// so a pull request waiting for a slot costs no verification a tick.
	if !e.expectsPublishedNote(policy) {
		return nil, needsSlot("no published note is expected from this box")
	}
	prior := e.readPriorNote(ctx, req)
	switch {
	case prior.err != nil:
		return nil, needsSlot("the box's note could not be read: " + run.WithoutOutput(prior.err))
	case prior.id == "":
		return nil, needsSlot("the commit has no note of its own")
	}
	own := e.judgeOwnNote(ctx, req, policy, true, prior, log)
	if !own.verdict.Skip() || !own.confirmed {
		return nil, needsSlot("no note of its own stands in for the gate: " + own.verdict.Reason)
	}
	return &own, nil
}

// slotlessRefusal says why req is no slotless run, or "".
func slotlessRefusal(req Request, policy isolation.Policy) string {
	event := req.Event.String()
	switch {
	case req.Event != isolation.EventPullRequest:
		return "only a pull request's skip runs without a slot; a push or tag still builds"
	case !policy.Skip:
		return "a fork's pull request is never granted a skip"
	case req.Pipeline.FromStatement():
		return "a plan built from statements is judged in its slot"
	case req.Retry != nil:
		return "the operator asked for the gate"
	case !slices.Equal(req.Pipeline.Steps(event), []config.Step{config.StepProve}):
		return "more than prove is routed for " + event
	case len(req.Pipeline.TasksFor(event)) > 0:
		return "a task is routed for " + event
	case len(req.Pipeline.Services) > 0:
		return "the gate starts services"
	}
	return ""
}

// priorNote is the box's note for the commit as it stood before warden ran
// in this run: "" for none. err is set when it could not be read, and then
// nothing this run trusts or publishes may rest on it.
type priorNote struct {
	id  string
	err error
	// adoptErr is why the remote's note could not be brought in (#384):
	// the box's own note is read regardless, and a skip without one says it.
	adoptErr error
	// remote is the remote's note before the gate, read only under
	// KILN_REATTESTED=compare: the one a comparison judges. remoteErr is
	// why it could not be read.
	remote    string
	remoteErr error
}

func (e *Engine) readPriorNote(ctx context.Context, req Request) priorNote {
	if e.Republisher == nil {
		return priorNote{err: errors.New("kiln cannot read the box's notes: no note republisher is configured")}
	}
	// The remote's note first, when the box holds none: a commit gated
	// elsewhere and pushed with its note is otherwise unknown to the box
	// until warden verify fetches it, after this read (#384).
	var adoptErr error
	if e.Adopter != nil {
		id, err := e.Adopter.AdoptRemoteNote(ctx, req.Dir, req.SHA)
		if err == nil {
			return priorNote{id: id}
		}
		adoptErr = err
	}
	id, err := e.Republisher.LocalNote(ctx, req.Dir, req.SHA)
	return priorNote{id: id, err: err, adoptErr: adoptErr}
}

// confirmGateNote binds a passing gate to the note it wrote, and that note to
// the remote (#206, #210).
//
// The note is the box's note after the gate, and only when the gate changed
// it: every warden note carries its own run id and time, so a note that is
// the same object as before the gate is an older gate's — older tools, older
// policy — left behind by a warden that wrote none this time. A note that
// changed is still not proof that warden wrote it: the gate's steps ran in a
// worktree that shares the box's notes. So before kiln records or pushes it,
// that exact object must verify as signed by a trusted key.
//
// A remote that already holds another note for the commit — an earlier run's,
// for the same commit gated again — stands for the commit when that exact
// note verifies; otherwise it is a conflict shown, never forced over.
func (e *Engine) confirmGateNote(
	ctx context.Context, req Request, r *run.Run, policy isolation.Policy, prior priorNote, log ports.Logger,
) error {
	note, noteErr := e.thisRunsNote(ctx, req, prior)
	held, err := e.remoteHolds(ctx, req, note)
	switch {
	case err == nil && held == noteNoRemote:
		// A local checkout with no remote: there was never anywhere to
		// publish to, and nobody else to verify against. Said, not failed —
		// the first `kiln run` on a new repository must not trip over it.
		log.Warn("no remote to confirm the provenance note on; it stays local", "remote", remoteOf(req))
		if noteErr == nil {
			r.ProofNote = note
		}
		return nil
	case err != nil:
		return err
	case held == noteSame:
		r.ProofNote = note
		return nil
	case held == noteOther:
		return e.standOnRemoteNote(ctx, req, r, policy, note, prior, log)
	case noteErr != nil:
		return noteErr
	}
	unpublished := fmt.Errorf("%w: the note for %s is not on %s "+
		"(warden could not push refs/notes/warden; its own warning is in the run's output)",
		ports.ErrProvenanceUnpublished, run.ShortSHA(req.SHA), remoteOf(req))
	err = e.publishNote(ctx, req, r, policy, note, unpublished, log)
	if err != nil && !errors.Is(err, errNoteUntrusted) {
		// Another note may have reached the remote meanwhile: a push that
		// raced this one, refused as a conflict.
		if again, herr := e.remoteHolds(ctx, req, note); herr == nil && again == noteOther {
			return e.standOnRemoteNote(ctx, req, r, policy, note, prior, log)
		}
	}
	if err == nil {
		r.ProofNote = note
	}
	return err
}

// standOnRemoteNote is acceptRemoteNote, recording the remote's note as the
// one the run stands on when it is accepted. Under compare, a re-attested
// note it does not accept is judged and recorded instead, and the gate's
// own note, which stays local, is the run's.
func (e *Engine) standOnRemoteNote(
	ctx context.Context, req Request, r *run.Run, policy isolation.Policy, own string, prior priorNote, log ports.Logger,
) error {
	theirs, err := e.acceptRemoteNote(ctx, req, policy, log)
	if err == nil {
		// Another note stands as the proof: compared here, with no note of
		// this gate's, so nothing is ever taken for this gate's replacement.
		if r.Reattested == nil {
			r.Reattested = e.compareReattested(ctx, req, policy, prior, "", log)
		}
		r.ProofNote = theirs
		return nil
	}
	// Compared once: the record is what decided, never made again; accept's
	// refusal, when it judged before the gate, is that record.
	rec := r.Reattested
	if rec == nil {
		rec = e.compareReattested(ctx, req, policy, prior, own, log)
		r.Reattested = rec
	} else if rec.Verified && !e.remoteStillHolds(ctx, req, rec.Note) {
		// Judged before the gate: the remote must still hold that note.
		rec.Verified, rec.Reason = false, "the remote's note changed during this gate, or could not be read after it"
	}
	// Verified means compare saw the remote still hold the note right after
	// checking it: that one look is the only one.
	if rec != nil && rec.Verified && own != "" {
		// The gate decided: its own note is the proof, once it verifies.
		if terr := e.trustOwnNote(ctx, req, policy, own); terr != nil {
			return terr
		}
		r.ProofNote = own
		return nil
	}
	return err
}

// remoteStillHolds says the remote holds note now, after it was verified.
func (e *Engine) remoteStillHolds(ctx context.Context, req Request, note string) bool {
	same, err := e.Republisher.RemoteNoteMatches(ctx, req.Dir, remoteOf(req), req.SHA, note)
	return err == nil && same
}

// ErrNeedsSlot is a slotless run given back: it needs a build slot, and
// nothing was recorded, posted or run.
var ErrNeedsSlot = errors.New("this run needs a build slot")

// errNoteUntrusted marks a note kiln refused to publish because it did not
// verify.
var errNoteUntrusted = errors.New("the note does not verify")

// acceptRemoteNote decides whether the note the remote holds for the commit,
// which is not this run's, stands for it (#210).
//
// The same commit gated twice — on a branch and a pull request ref, or again
// after a failed verify — leaves the remote with the first gate's note and
// the box with the second's, which no push may replace. That first note is
// as good a proof as this run's when it verifies, as that exact object,
// signed by a trusted key for this commit; and the remote must still hold
// that object afterwards. Anything else is the conflict it looks like.
func (e *Engine) acceptRemoteNote(ctx context.Context, req Request, policy isolation.Policy, log ports.Logger) (string, error) {
	remote := remoteOf(req)
	conflict := func(why string) (string, error) {
		return "", fmt.Errorf("%w: %s holds a different note for %s than the one this run's gate wrote, and %s",
			ports.ErrProvenanceUnpublished, remote, run.ShortSHA(req.SHA), why)
	}
	if e.NoteVerifier == nil {
		return conflict("kiln has no verifier to check it with")
	}
	theirs, err := e.Republisher.RemoteNote(ctx, req.Dir, remote, req.SHA)
	switch {
	case err != nil:
		return conflict("it could not be read: " + run.WithoutOutput(err))
	case theirs == "":
		return conflict("it is gone again")
	}
	// A refusal keeps its own reason; the policy speaks for a note that
	// verified but is a re-attestation.
	switch v := e.NoteVerifier.VerifyNote(ctx, req.Dir, req.SHA, theirs, policy); {
	case reattestedNamed(v):
		return conflict("it is a re-attested note, and " + e.reattestedRule())
	case !v.Skip():
		return conflict("it does not verify: " + v.Reason)
	}
	if same, err := e.Republisher.RemoteNoteMatches(ctx, req.Dir, remote, req.SHA, theirs); err != nil || !same {
		return conflict("it changed while it was verified")
	}
	log.Info("the remote already holds a trusted note for this commit; it stands for this gate",
		"remote", remote, "note", theirs)
	return theirs, nil
}

// thisRunsNote is the object id of the note this run's gate wrote, or
// ErrProvenanceUnpublished when there is none kiln can tell apart from an
// older one.
func (e *Engine) thisRunsNote(ctx context.Context, req Request, prior priorNote) (string, error) {
	if prior.err != nil {
		return "", fmt.Errorf("%w: could not read the box's note for %s before the gate, "+
			"so cannot tell the note this run wrote: %w", ports.ErrProvenanceUnpublished, run.ShortSHA(req.SHA), prior.err)
	}
	note, err := e.Republisher.LocalNote(ctx, req.Dir, req.SHA)
	switch {
	case err != nil:
		return "", fmt.Errorf("%w: could not read the note the gate wrote for %s: %w",
			ports.ErrProvenanceUnpublished, run.ShortSHA(req.SHA), err)
	case note == "":
		return "", fmt.Errorf("%w: warden wrote no note for %s in this run",
			ports.ErrProvenanceUnpublished, run.ShortSHA(req.SHA))
	case note == prior.id:
		return "", fmt.Errorf("%w: warden wrote no new note for %s in this run; "+
			"the box's note is an earlier gate's and is not published as this run's",
			ports.ErrProvenanceUnpublished, run.ShortSHA(req.SHA))
	}
	return note, nil
}

// noteOnRemote is what the remote holds for a commit, compared with a note.
type noteOnRemote int

const (
	noteAbsent   noteOnRemote = iota // no note for the commit
	noteSame                         // exactly the note
	noteOther                        // a different note for the commit
	noteNoRemote                     // no such remote: a local checkout
)

// remoteHolds compares the remote's note for the commit with note. An error
// is ErrProvenanceUnpublished: a remote that could not be asked is not an
// answer either way.
func (e *Engine) remoteHolds(ctx context.Context, req Request, note string) (noteOnRemote, error) {
	return e.remoteHoldsFor(ctx, req, req.SHA, note)
}

// remoteHoldsFor is remoteHolds for any commit's note: the run's own, or the
// one a tree-keyed reuse lends its proof from.
func (e *Engine) remoteHoldsFor(ctx context.Context, req Request, sha, note string) (noteOnRemote, error) {
	remote := remoteOf(req)
	unconfirmed := func(err error) (noteOnRemote, error) {
		return noteAbsent, fmt.Errorf("%w: could not confirm the note for %s is on %s: %w",
			ports.ErrProvenanceUnpublished, run.ShortSHA(sha), remote, err)
	}
	published, err := e.Notes.Published(ctx, req.Dir, remote, sha)
	switch {
	case errors.Is(err, ports.ErrNoRemote):
		return noteNoRemote, nil
	case err != nil:
		return unconfirmed(err)
	case !published:
		return noteAbsent, nil
	case note == "":
		return noteOther, nil
	}
	same, err := e.Republisher.RemoteNoteMatches(ctx, req.Dir, remote, sha, note)
	switch {
	case err != nil:
		return unconfirmed(err)
	case same:
		return noteSame, nil
	default:
		return noteOther, nil
	}
}

// notePushTimeout bounds kiln's own push of a note and the read of the
// remote's that confirms it.
const notePushTimeout = 2 * time.Minute

// publishNote pushes note, the one warden wrote in this run and could not
// push itself, and confirms the remote holds that same note (#193).
//
// Warden pushes from inside the gate, whose environment holds no kiln
// token, so on a box whose remote is HTTPS with kiln's token its push fails.
// Kiln's own git holds the token and pushes instead.
//
// The note is verified first, as that exact object, and the box must still
// hold it afterwards: a note the gate's own steps wrote is not warden's. Only
// then is it recorded on r, whatever happens next, so a republish of a run
// that fails here pushes this note and no other.
//
// Where the commit's warden posts its own status, which it posts only from a
// run in which it pushed the note, kiln asks warden to post it for the note
// it pushed, in this same run and as a republish does (#355): the clone's
// remote checked to be the box's pinned one before anything is pushed, then
// publishProof. A box that cannot ask, or whose clone's remote is not the
// pinned one, pushes nothing and returns unpublished: the recorded note is
// the republish's to decide on (#200). A status that does not land fails the
// run with the note out and recorded but not refused, so exactly one
// republish asks again before the gate does.
func (e *Engine) publishNote(
	ctx context.Context, req Request, r *run.Run, policy isolation.Policy, note string, unpublished error, log ports.Logger,
) error {
	posts, postsErr := e.Republisher.WardenPostsStatus(ctx, req.Dir, req.SHA)
	if err := e.trustOwnNote(ctx, req, policy, note); err != nil {
		if postsErr != nil || posts {
			return unpublished
		}
		return err
	}
	r.Note = note
	switch {
	case postsErr != nil:
		log.Warn("cannot tell whether warden posts its own status for this commit; kiln leaves the note for a republish",
			"note", note, "err", run.WithoutOutput(postsErr))
		return unpublished
	case !posts:
		log.Info("warden could not push its note; kiln publishes it", "remote", remoteOf(req), "note", note)
		return e.publishProof(ctx, req, r, note, false, notePushTimeout, log)
	case !e.canPublishStatus(ctx):
		log.Info("warden posts its own status for this commit and this box cannot ask for it; "+
			"kiln leaves the note for a republish", "note", note)
		return unpublished
	}
	// One deadline from the remote check on, as in a republish: publishProof
	// keeps it, being the earlier of its own and this one.
	remoteCtx, cancel := context.WithTimeout(ctx, notePushTimeout)
	defer cancel()
	if err := e.StatusPublisher.PinnedRemote(remoteCtx, req.Dir, remoteOf(req)); err != nil {
		log.Warn("the clone's remote is not the box's pinned repository; kiln pushes nothing",
			"remote", remoteOf(req), "err", run.WithoutOutput(err))
		return unpublished
	}
	log.Info("warden could not push its note; kiln publishes it and asks warden for its status",
		"remote", remoteOf(req), "note", note)
	return e.publishProof(remoteCtx, req, r, note, true, notePushTimeout, log)
}

// trustOwnNote says why kiln may not push note, the box's note this run's
// gate wrote, or nil when it may: that exact object verifies, and the box
// still holds it afterwards.
func (e *Engine) trustOwnNote(ctx context.Context, req Request, policy isolation.Policy, note string) error {
	untrusted := func(why string) error {
		return fmt.Errorf("%w: kiln does not publish the box's note %s for %s: %w: %s",
			ports.ErrProvenanceUnpublished, note, run.ShortSHA(req.SHA), errNoteUntrusted, why)
	}
	if e.NoteVerifier == nil {
		return untrusted("no verifier is configured")
	}
	if v := e.NoteVerifier.VerifyNote(ctx, req.Dir, req.SHA, note, policy); !v.Skip() {
		return untrusted(v.Reason)
	}
	if now, err := e.Republisher.LocalNote(ctx, req.Dir, req.SHA); err != nil || now != note {
		return untrusted("it changed while it was verified")
	}
	return nil
}

// expectsPublishedNote says whether this run's gate is one whose note must
// reach the remote before the run counts.
//
// The trusted runs — a branch, a tag, a same-repository pull request — are the
// ones whose notes kiln itself would accept in place of the gate, and the ones
// warden signs and publishes. A fork's gate runs with nothing to push with, so
// no note of its is expected anywhere.
func (e *Engine) expectsPublishedNote(policy isolation.Policy) bool {
	// policy.Skip alone: no fork is granted a skip, and a run that is
	// granted one has its note confirmed, whatever else it claims.
	return e.Notes != nil && policy.Skip
}

// ownRepository says whether this run's gate works in a repository of its
// own: the prover's decision (ports.OwnRepositories), never a second one
// here. No note is expected from such a gate (#350). Confined, it cannot
// read the box's warden key, and its note verifies against no key the box
// trusts. Unconfined (KILN_CONFINE=off, or a kernel without Landlock), it
// may sign with that key and push its note itself; kiln takes nothing from
// the repository it ran in either way. Its check
// rests on the verdict alone, and the merge's push runs the gate again. A
// skip such a run takes still rests on a note confirmed on the remote.
func (e *Engine) ownRepository(policy isolation.Policy) bool {
	own, ok := e.Prover.(ports.OwnRepositories)
	return ok && own.OwnRepository(policy)
}

// confirmSkip decides whether a trusted note may still stand in for the gate,
// reporting whether the note is already confirmed on the remote.
//
// The skip rests on one note object (#199): the one the box held before
// warden verified it, still held after, and held by the remote too. A note
// replaced on the box during verify, or a remote holding any other note for
// the commit — another signer's, an unsigned or partial one — is not what was
// verified, and the gate runs instead.
func (e *Engine) confirmSkip(
	ctx context.Context, req Request, policy isolation.Policy, verdict ports.ProvenanceResult, prior priorNote, log ports.Logger,
) (ports.ProvenanceResult, bool) {
	reprove := func(why string) (ports.ProvenanceResult, bool) {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: verdict.Reason + ", but " + why}, false
	}
	if e.lastFailedOnPublication(req) {
		// The note may well be on the remote by now — #607's was, published as
		// a side effect of a later run — but warden posts its status only from
		// a run in which it published the note itself, so only a re-prove
		// completes the recovery.
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "the last run's note did not reach " +
			remoteOf(req) + ": re-proving so warden publishes it and posts the gate's status"}, false
	}
	if prior.err != nil {
		return reprove("kiln could not read which note it verified: " + run.WithoutOutput(prior.err) + ": re-proving")
	}
	if prior.id == "" && prior.adoptErr != nil {
		return reprove("kiln could not bring the remote's note for " + run.ShortSHA(req.SHA) + " in (" +
			run.WithoutOutput(prior.adoptErr) + "): re-proving")
	}
	if prior.id == "" {
		return reprove("the box holds no note for " + run.ShortSHA(req.SHA) + " to stand in for the gate: re-proving")
	}
	if now, err := e.Republisher.LocalNote(ctx, req.Dir, req.SHA); err != nil || now != prior.id {
		return reprove("the box's note changed while it was verified: re-proving")
	}
	// The same id before and after warden verified the notes ref does not
	// mean the ref held that note while warden read it: an untrusted run can
	// move the ref to a signed note and back. The skip stands on prior.id, so
	// that exact object is what must verify (#213).
	if e.NoteVerifier == nil {
		return reprove("no verifier for one exact note is configured: re-proving")
	}
	switch v := e.NoteVerifier.VerifyNote(ctx, req.Dir, req.SHA, prior.id, policy); {
	case reattestedNamed(v):
		return reprove("the box's note " + prior.id + " is a re-attested note, and " + e.reattestedRule() + ": re-proving")
	case !v.Skip():
		return reprove("the box's note " + prior.id + " does not verify as that object (" + v.Reason + "): re-proving")
	}
	held, err := e.remoteHolds(ctx, req, prior.id)
	switch {
	case err != nil:
		return reprove(strings.TrimPrefix(run.WithoutOutput(err), ports.ErrProvenanceUnpublished.Error()+": ") +
			": re-proving so warden publishes it")
	case held == noteNoRemote:
		log.Warn("no remote to confirm the provenance note on; it stays local", "remote", remoteOf(req))
	case held == noteAbsent:
		return reprove("the note for " + run.ShortSHA(req.SHA) + " is not on " + remoteOf(req) +
			": re-proving so warden publishes it")
	case held == noteOther:
		return reprove(remoteOf(req) + " holds a different note for " + run.ShortSHA(req.SHA) +
			" than the one this box verified: re-proving")
	}
	return verdict, true
}

// lastFailedOnPublication reports whether the latest failed run of this
// commit on this ref passed its gate but could not publish the note.
func (e *Engine) lastFailedOnPublication(req Request) bool {
	if e.Store == nil {
		return false
	}
	_, _, latest := failureHistory(e.Store, req.SHA, req.Ref)
	return latest != nil && latest.Cause == run.CauseProvenance
}

// remoteOf is the remote the box fetches from, which is the one warden pushes
// its notes to and everybody else verifies against.
func remoteOf(req Request) string {
	if req.Pipeline.Watch.Remote == "" {
		return "origin"
	}
	return req.Pipeline.Watch.Remote
}

// doPublish produces every artifact the pipeline routes to this event — if,
// and only if, the policy also allows it.
func (e *Engine) doPublish(
	ctx context.Context, req Request, r *run.Run, policy isolation.Policy,
	gate ports.ProvenanceResult, log ports.Logger,
) error {
	wanted := req.Pipeline.ArtifactsFor(req.Event.String())

	// The overrule, stated plainly. A caller asking to publish on a fork pull
	// request is not an error to reject loudly — an automated surface may
	// simply have passed the pipeline through — but it must be visible in the
	// log, or an operator will spend an afternoon wondering where their image
	// went.
	if len(wanted) > 0 && !policy.Publish {
		log.Warn("publish suppressed by isolation policy",
			"artifacts", len(wanted), "event", req.Event.String(), "fork", req.Fork,
			"why", "a pull request head is a proposal, not a release; RollOps deploys from branches and tags")
		return nil
	}
	if len(wanted) == 0 || !policy.Publish {
		return nil
	}

	r.Phase = run.PhasePublishing
	e.persist(r, log)
	e.report(ctx, func() error { return e.Checks.Start(ctx, ports.NamePublish, req.SHA) }, log, ports.NamePublish)

	var produced []run.Artifact
	err := e.checkPlan(ctx, req, wanted)
	var found map[int]ports.PublishedImage
	if err == nil {
		found, err = e.lookAtRelease(ctx, req, wanted, log)
	}
	var vsa []byte
	if err == nil {
		vsa, err = e.sourceSummary(ctx, req, r, log)
	}
	if err == nil {
		produced, err = e.publishAll(ctx, req, r, wanted, found, e.provenanceInput(req, r, policy, gate), vsa, log)
	}
	if err == nil {
		err = e.stillPublished(ctx, req, wanted, found)
	}

	conclusion, title, summary := ports.PublishSummary(produced, err)
	e.report(ctx, func() error {
		return e.complete(ctx, ports.NamePublish, req.SHA, conclusion, title, summary)
	}, log, ports.NamePublish)

	if err != nil {
		log.Error("publish failed", "err", err)
		return err
	}
	return nil
}

// lookAtRelease reads, for a tag's release, what each image already has in
// the registry (#374), before anything is built: an image found half
// published refuses the run unless the operator named it to replace, and a
// registry it cannot read refuses it too. Other events publish as before.
func (e *Engine) lookAtRelease(
	ctx context.Context, req Request, artifacts []config.Artifact, log ports.Logger,
) (map[int]ports.PublishedImage, error) {
	if e.Release == nil || req.Event != isolation.EventTag {
		return nil, nil
	}
	found := map[int]ports.PublishedImage{}
	named := map[string]string{} // image -> the digest the operator named
	for _, n := range req.ReplaceUnproven {
		if at := strings.LastIndex(n, "@"); at > 0 {
			named[n[:at]] = n[at+1:]
		}
	}
	used := map[string]bool{}
	var half, wrong []string
	for i, a := range artifacts {
		if a.Kind != config.KindImage {
			continue
		}
		got, err := e.Release.Inspect(ctx, releaseRequest(req, a))
		if err != nil {
			return nil, fmt.Errorf("publish: what the release already published cannot be read, nothing was built: image %s: %w",
				a.Image, err)
		}
		switch got.State {
		case ports.ImageComplete, ports.ImageHalf:
			found[i] = got
		}
		d, isNamed := named[a.Image]
		switch {
		case got.State == ports.ImageHalf && !isNamed:
			half = append(half, fmt.Sprintf("image %s at %s: %s", a.Image, got.Digest, got.Why))
		case got.State == ports.ImageHalf && d != got.Digest:
			wrong = append(wrong, fmt.Sprintf("--replace-unproven names %s@%s, but its tags name %s now", a.Image, d, got.Digest))
			used[a.Image] = true
		case got.State == ports.ImageHalf:
			used[a.Image] = true
		case got.State == ports.ImageComplete && isNamed:
			log.Warn("--replace-unproven names an image published with its proof: it is left as it is", "image", a.Image)
			used[a.Image] = true
		}
	}
	for _, n := range req.ReplaceUnproven {
		if at := strings.LastIndex(n, "@"); at <= 0 || !used[n[:at]] {
			wrong = append(wrong, fmt.Sprintf("--replace-unproven names %s, an image this release does not find half published", n))
		}
	}
	if len(wrong) > 0 {
		return nil, fmt.Errorf("publish: %s: nothing was built: %s", req.Ref, strings.Join(wrong, "; "))
	}
	if len(half) > 0 {
		return nil, fmt.Errorf("publish: %s was published before without the proof a release carries, nothing was built: %s. "+
			"Rebuild it and move its tags with --replace-unproven <image>@<digest>, once you know where it came from",
			req.Ref, strings.Join(half, "; "))
	}
	return found, nil
}

// stillPublished checks, after the run, that each image it left as it was
// is still named by its tags: a push between the look and the end would
// make the release another than the one verified (#374).
func (e *Engine) stillPublished(ctx context.Context, req Request, artifacts []config.Artifact, found map[int]ports.PublishedImage) error {
	for i, a := range artifacts {
		got, ok := found[i]
		if !ok || got.State != ports.ImageComplete {
			continue
		}
		if err := e.Release.Unchanged(ctx, releaseRequest(req, a), got.Digest); err != nil {
			return fmt.Errorf("publish: image %s, left as it was at %s, changed during the run: %w", a.Image, got.Digest, err)
		}
	}
	return nil
}

// releaseRequest is the publish request the release check reads one image
// of a tag's release by.
func releaseRequest(req Request, a config.Artifact) ports.PublishRequest {
	return ports.PublishRequest{RepoDir: req.Dir, SHA: req.SHA, Ref: req.Ref, Remote: remoteOf(req), Artifact: a}
}

// publishAll runs each artifact's publisher in order, stopping at the first
// failure.
//
// Stopping rather than continuing is deliberate. The artifacts of one commit
// are a set, not independent jobs: a release whose image built but whose
// binaries did not is a half-published version, and carrying on would hide
// which half is missing behind a second, unrelated error. Whatever succeeded
// before the failure is still recorded, so the operator can see how far it got.
func (e *Engine) publishAll(
	ctx context.Context, req Request, r *run.Run, artifacts []config.Artifact,
	found map[int]ports.PublishedImage, prov ports.AttestInput, sourceVSA []byte, log ports.Logger,
) ([]run.Artifact, error) {
	produced := make([]run.Artifact, 0, len(artifacts))

	for i, artifact := range artifacts {
		if got, ok := found[i]; ok && got.State == ports.ImageComplete {
			// Published with its proof by an earlier run of this tag: left
			// as it is, its digest recorded as this release's (#374).
			entry := run.Artifact{
				Kind: string(config.KindImage), Reference: artifact.Image + "@" + got.Digest, Digest: got.Digest,
				Names: got.Tags, Signed: true, Attested: true, Reused: true,
			}
			r.AddArtifact(entry)
			produced = append(produced, entry)
			e.persist(r, log)
			log.Info("already published with its proof, left as it is",
				"reference", entry.Reference, "builder", got.Builder)
			continue
		}
		publisher := e.publisherFor(artifact)
		if publisher == nil {
			return produced, fmt.Errorf("engine: no publisher for artifact kind %q", artifact.Kind)
		}

		var res ports.PublishResult
		// Each artifact gets its own budget. A release that cross-compiles
		// four targets should not have its clock started by the image build
		// that preceded it.
		err := e.withPhaseTimeout(ctx, "publish "+string(artifact.Kind), func(ctx context.Context) error {
			var pubErr error
			res, pubErr = publisher.Publish(ctx, ports.PublishRequest{
				RepoDir:    req.Dir,
				SHA:        req.SHA,
				Ref:        req.Ref,
				Remote:     remoteOf(req),
				Artifact:   artifact,
				Provenance: prov,
				SourceVSA:  sourceVSA,
				Output:     req.Output,
			})
			return pubErr
		})
		if err != nil {
			return produced, fmt.Errorf("publish[%d] (%s): %w", i, artifact.Kind, err)
		}

		entry := run.Artifact{
			Kind:      string(res.Kind),
			Reference: res.Reference,
			Digest:    res.Digest,
			Names:     res.Tags,
			Signed:    res.Signed,
			Attested:  res.Attested,
		}
		if got, ok := found[i]; ok && got.State == ports.ImageHalf {
			entry.Replaced = got.Digest
		}
		r.AddArtifact(entry)
		produced = append(produced, entry)
		e.persist(r, log)

		log.Info("published",
			"kind", string(res.Kind), "reference", res.Reference,
			"digest", res.Digest, "signed", res.Signed, "attested", res.Attested)
	}
	return produced, nil
}

// checkPlan checks every artifact the run publishes before the first is
// published (#374): a plan that cannot finish publishes nothing.
func (e *Engine) checkPlan(ctx context.Context, req Request, wanted []config.Artifact) error {
	if e.PlanCheck == nil {
		return nil
	}
	if err := e.PlanCheck.CheckPlan(ctx, req.Dir, req.SHA, wanted); err != nil {
		return fmt.Errorf("publish: the plan cannot finish, nothing was published: %w", err)
	}
	return nil
}

// sourceSummary fetches warden's verdict for the commit, once per run.
//
// Best-effort. A repository still adopting warden, or a commit whose note has
// not been written, publishes build provenance without the source half rather
// than failing — refusing would make adoption all-or-nothing. The absence is
// logged, because "no source summary attached" is something an operator
// enforcing one downstream needs to be able to find out about here rather than
// at deploy time.
//
// The summary is of the note the run stood on (r.ProofNote), never of
// whatever the box's notes ref names by now: a gate, or a process it left
// behind, can point that ref at another signed note between the run's
// decision and its publish (#242). The note the summary was made from is read
// back and must be that one; it is recorded on the run.
//
// Any failure to make it is "nothing to attach", except ports.ErrSummarySigner:
// a box that names an SSH signer got no summary signed by that key, because
// warden signed with another (it does so without a word when it cannot use
// the key) or signed nothing. That error fails the publish, since every
// consumer pinning the key would reject the summary or miss it.
func (e *Engine) sourceSummary(ctx context.Context, req Request, r *run.Run, log ports.Logger) ([]byte, error) {
	if e.SourceAttester == nil {
		return nil, nil
	}
	switch {
	case r.ProvenBy != "":
		log.Warn("no source summary to attach: the proof is another commit's note (a tree-keyed reuse)",
			"proven_by", r.ProvenBy)
		return nil, nil
	case r.ProofNote == "":
		log.Warn("no source summary to attach: the run stands on no note of its commit's it verified")
		return nil, nil
	}
	sum, err := e.SourceAttester.SourceAttestation(ctx, req.Dir, req.SHA, req.Ref, r.ProofNote)
	switch {
	case errors.Is(err, ports.ErrSummarySigner):
		return nil, err
	case err != nil:
		log.Warn("no source summary to attach", "note", r.ProofNote, "err", err)
		return nil, nil
	case sum.Note != r.ProofNote:
		log.Warn("no source summary to attach: it was made from another note than the run stood on",
			"note", r.ProofNote, "made_from", sum.Note)
		return nil, nil
	}
	r.SourceNote = sum.Note
	return sum.VSA, nil
}

// provenanceInput assembles the run-level facts every artifact's attestation
// shares. The publisher adds the subject, which is the only part that is not
// known until the artifact exists.
func (e *Engine) provenanceInput(
	req Request, r *run.Run, policy isolation.Policy, gate ports.ProvenanceResult,
) ports.AttestInput {
	return ports.AttestInput{
		Repo:  req.Repo,
		SHA:   req.SHA,
		Ref:   req.Ref,
		Event: req.Event.String(),
		// A build that could not see the operator's credentials is a
		// materially different build, and a reader deciding what to trust
		// should not have to infer it from the event name.
		Isolated:     !policy.Secrets,
		GateTool:     "warden",
		GateVerified: true, // kiln does not reach a publish otherwise
		GateReproved: !r.Skipped,
		GateReason:   gate.Reason,
		KilnVersion:  e.KilnVersion,
		ToolVersions: e.ToolVersions,
		InvocationID: r.ID,
		StartedOn:    r.StartedAt,
	}
}

// publisherFor selects the publisher for an artifact kind. A nil result is a
// configuration kiln cannot honour, which the caller turns into a failure
// rather than a silent no-op.
func (e *Engine) publisherFor(a config.Artifact) ports.Publisher {
	switch a.Kind {
	case config.KindBinaries:
		return e.ReleasePublisher
	case config.KindImage:
		return e.Publisher
	default:
		return nil
	}
}

// completeTimeout bounds a check's completion once the run's own context is
// gone.
const completeTimeout = 30 * time.Second

// complete finishes a check on a context that outlives the run's: a run
// cancelled because its head moved (#245), or by its deadline, must still
// tell GitHub, or the commit's check stays "in progress" for good.
func (e *Engine) complete(ctx context.Context, name, sha string, c ports.Conclusion, title, summary string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), completeTimeout)
	defer cancel()
	return e.Checks.Complete(ctx, name, sha, c, title, summary)
}

// report performs a best-effort Checks call.
//
// A run that built and signed a correct artifact must not be recorded as
// failed because GitHub was unreachable while Kiln tried to say so. The
// artifact is the deliverable; the Check is the announcement.
func (e *Engine) report(ctx context.Context, fn func() error, log ports.Logger, name string) {
	if err := fn(); err != nil {
		log.Warn("could not report to github", "check", name, "err", err)
	}
	_ = ctx
}

// persist saves the run, logging rather than failing on a storage error. The
// ledger is runtime bookkeeping; git is the desired state. Losing a write
// costs a duplicate build on the next tick, never correctness.
// RunScheduled executes the tasks a schedule is due to fire.
//
// A separate entry point from Execute rather than a fourth event, because a
// scheduled run is a different animal: there is no new commit, nothing is
// proven, and nothing is published. It runs named errands against the head of
// a branch. Squeezing it into the event model would mean answering "may a
// schedule publish?" — and the honest answer, "no, because a schedule is not
// evidence that anything changed", is better expressed by not offering it.
func (e *Engine) RunScheduled(ctx context.Context, req Request, tasks []config.NamedTask) (*run.Run, error) {
	// The ledger records the run as a schedule, and the task's KILN_EVENT
	// says the same, so a script can tell a scheduled tick from a push.
	// isolation.Event names the forge events; schedule is not one of them,
	// so this path decides its policy with scheduledPolicy, not isolation.For.
	req.Event = isolation.Event(config.ScheduleEvent)
	r := run.New(req.SHA, req.Ref, config.ScheduleEvent, false, req.Repo)
	r.Trigger = run.TriggerScheduled
	log := e.Log.With("run", r.ID, "sha", run.ShortSHA(req.SHA), "event", config.ScheduleEvent)

	if e.Tasks == nil || len(tasks) == 0 {
		r.Succeed()
		return r, nil
	}
	if strings.TrimSpace(req.SHA) == "" {
		err := errors.New("engine: no commit to run scheduled tasks against")
		return e.failed(r, err, log)
	}

	// A scheduled task may hold secrets (it opens a pull request), so the
	// tick is held to a trusted run's rule (#141, #167).
	err := e.trustedMayStart(ctx, req.Dir, req.Slot, log)
	endStartChecks(req.Slot)
	if err != nil {
		return e.failed(r, err, log)
	}

	r.Phase = run.PhaseTasks
	e.persist(r, log)
	log.Info("scheduled tasks", "count", len(tasks))

	if e.Worktrees == nil {
		return r, fmt.Errorf("engine: no worktree provider configured")
	}
	err = e.Worktrees.With(ctx, req.Dir, req.SHA, func(tree ports.Checkout) error {
		return e.runTasks(ctx, req, r, scheduledPolicy, tasks, tree, log)
	})
	if err != nil {
		return e.failed(r, err, log)
	}

	r.Succeed()
	e.persist(r, log)
	return r, nil
}

// scheduledPolicy is what one scheduled task may do.
//
// A schedule fires on the operator's own tracked branch, never a fork head,
// so its installed dependencies are the repository's own. It is not a push:
// nothing changed, so it neither publishes nor stands in a warden note for a
// prove. The write credential belongs to the task that opens a pull request
// and to no other task in the same tick: a scan due in the same minute as a
// remediator does not need it, and must not see it.
func scheduledPolicy(nt config.NamedTask) isolation.Policy {
	return isolation.Policy{
		Secrets:      nt.Task.PullRequest != nil,
		Dependencies: true,
	}
}

// startServices brings up the pipeline's service containers.
func (e *Engine) startServices(
	ctx context.Context, req Request, r *run.Run, log ports.Logger,
) (ports.ServiceSet, error) {
	if e.Services == nil || len(req.Pipeline.Services) == 0 {
		return ports.NoServices(), nil
	}
	log.Info("starting services", "count", len(req.Pipeline.Services))

	set, err := e.Services.Start(ctx, req.Pipeline.Services, r.ID)
	if err != nil {
		return ports.NoServices(), fmt.Errorf("services: %w", err)
	}
	return set, nil
}

// doTasks runs every task routed to this event.
//
// Unlike publish, one failure does not stop the rest. The artifacts of a
// commit are a set and a half-published release is incoherent; tasks are
// independent errands, and refusing to upload a scan because a docs build
// broke would just hide the second problem behind the first. Every task
// reports its own check, and the run fails if any intolerable one did.
func (e *Engine) doTasks(
	ctx context.Context, req Request, r *run.Run, policy isolation.Policy, log ports.Logger,
) error {
	if e.Tasks == nil {
		return nil
	}
	wanted := req.Pipeline.TasksFor(req.Event.String())
	if len(wanted) == 0 {
		return nil
	}

	r.Phase = run.PhaseTasks
	e.persist(r, log)

	// One disposable checkout for the whole set, pinned to the commit.
	//
	// Not the operator's working copy, for the same reason prove and publish
	// are not: a task runs repository-authored commands, and an uncommitted
	// edit sitting in that checkout would silently become part of what the
	// task saw — or, for a task that writes, part of what the operator finds
	// afterwards. One tree for all tasks rather than one each: they belong to
	// the same commit, and a task that leaves a file behind for the next one
	// is a legitimate thing to want.
	// The task runner's own execer, rather than a second one on the engine:
	// there is exactly one subprocess seam in this path and duplicating it
	// would mean a test could stub one and not the other.
	return e.Worktrees.With(ctx, req.Dir, req.SHA, func(tree ports.Checkout) error {
		return e.runTasks(ctx, req, r, func(config.NamedTask) isolation.Policy { return policy }, wanted, tree, log)
	})
}

// runTasks executes the routed tasks inside an already-prepared worktree.
func (e *Engine) runTasks(
	ctx context.Context, req Request, r *run.Run,
	policyFor func(config.NamedTask) isolation.Policy,
	wanted []config.NamedTask, tree ports.Checkout, log ports.Logger,
) error {
	dir := tree.Dir
	var failed []string
	for _, nt := range wanted {
		paths := e.taskPaths(ctx, req, nt, dir)
		if paths.skip {
			title := "Skipped: nothing it is about changed"
			e.report(ctx, func() error {
				return e.complete(ctx, ports.TaskName(nt.Name), req.SHA, ports.ConclusionSkipped, title, paths.why)
			}, log, ports.TaskName(nt.Name))
			r.Tasks = append(r.Tasks, run.Task{
				Name: nt.Name, Skipped: true, Definition: paths.definition, Base: paths.base, Why: paths.why,
			})
			log.Info("task skipped by its paths", "task", nt.Name, "why", paths.why)
			continue
		}
		policy := policyFor(nt)
		e.report(ctx, func() error {
			return e.Checks.Start(ctx, ports.TaskName(nt.Name), req.SHA)
		}, log, ports.TaskName(nt.Name))

		var output strings.Builder
		result := ports.TaskResult{}
		err := e.withPhaseTimeout(ctx, "task "+nt.Name, func(ctx context.Context) error {
			result = e.Tasks.Run(ctx, ports.TaskRequest{
				Name: nt.Name, Task: nt.Task,
				Dir: dir, Git: tree.Git, SHA: req.SHA, Ref: req.Ref, Event: req.Event.String(),
				Watched: req.Pipeline.Watch.Ref,
				Policy:  policy, ServiceEnv: req.ServiceEnv,
				// Tee: the operator watching a terminal sees it live, and the
				// check body gets the same text without a second run.
				Output: io.MultiWriter(&output, orDiscard(req.Output)),
			})
			return result.Err
		})
		// A timeout is the phase's error, not the command's, and it must reach
		// the check body — otherwise a task killed at the deadline reports
		// only whatever it had printed before it hung.
		if err != nil && result.Err == nil {
			result.Err = err
			result.Tolerated = nt.Task.AllowFailure
		}

		// Retention runs whether the task passed or failed — especially when
		// it failed. The log that explains a failure is the thing somebody
		// wants after the worktree is gone, and keeping it only on success
		// would withhold it in exactly the case it matters.
		if len(nt.Task.Keep) > 0 && e.KeepRoot != "" {
			kept, kerr := e.Tasks.Keep(dir, e.Tasks.KeepDir(e.KeepRoot, r.ID, nt.Name), nt.Task.Keep)
			for _, f := range kept {
				fmt.Fprintf(&output, "kept %s (%d bytes)\n", f.Name, f.Bytes)
			}
			if kerr != nil {
				// Not fatal to the task: the command did its job. But it is
				// reported, because retention that quietly kept nothing looks
				// identical to a task that produced nothing.
				fmt.Fprintf(&output, "retention: %v\n", kerr)
				log.Warn("could not keep task output", "task", nt.Name, "err", kerr)
			}
		}

		// Proposing runs only for a task that succeeded. Committing whatever a
		// failed remediation left behind would open a pull request full of a
		// half-applied fix, which is worse than no pull request.
		if spec := nt.Task.PullRequest; spec != nil && result.Err == nil {
			proposal, perr := e.Tasks.Propose(ctx, ports.TaskRequest{
				Name: nt.Name, Task: nt.Task, Dir: dir, Git: tree.Git, SHA: req.SHA,
				Ref: req.Ref, Event: req.Event.String(), Policy: policy,
				Watched: req.Pipeline.Watch.Ref,
			}, *spec, e.Proposer)
			if perr != nil {
				result.Err = perr
				result.Tolerated = nt.Task.AllowFailure
			}
			fmt.Fprintf(&output, "\n%s\n", proposal.Summary())
			log.Info("task proposal", "task", nt.Name, "outcome", proposal.Summary())
		}

		conclusion, title, summary := ports.TaskSummary(result.Err, result.Tolerated, output.String())
		e.report(ctx, func() error {
			return e.complete(ctx, ports.TaskName(nt.Name), req.SHA, conclusion, title, summary)
		}, log, ports.TaskName(nt.Name))

		r.Tasks = append(r.Tasks, run.Task{
			Name: nt.Name, OK: result.OK(), Tolerated: result.Tolerated,
			NotApplicable: result.NotApplicable(),
			Duration:      result.Duration.String(),
			Definition:    paths.definition, Base: paths.base, Why: paths.why,
		})

		switch {
		case result.Err == nil:
			log.Info("task passed", "task", nt.Name, "duration", result.Duration.String())
		case result.NotApplicable():
			// Not added to failed. A failed run is retried, and this commit
			// will predate the same file on every retry; letting the run
			// succeed is what settles it in the ledger.
			log.Info("task not applicable to this commit", "task", nt.Name, "reason", result.Err)
		case result.Tolerated:
			log.Warn("task failed, tolerated", "task", nt.Name, "err", result.Err)
		default:
			log.Error("task failed", "task", nt.Name, "err", result.Err)
			failed = append(failed, nt.Name)
		}
	}

	if e.KeepRoot != "" {
		keep := e.KeepRuns
		if keep <= 0 {
			keep = DefaultKeepRuns
		}
		if err := e.Tasks.Sweep(e.KeepRoot, keep); err != nil {
			// Housekeeping never fails a run: that would be the disk-space
			// protection causing the outage it exists to prevent.
			log.Warn("could not sweep old task output", "err", err)
		}
	}

	if len(failed) > 0 {
		return fmt.Errorf("%w: %s", ports.ErrTaskFailed, strings.Join(failed, ", "))
	}
	return nil
}

// pathsVerdict is whether a task's paths skip it, and why (#400).
type pathsVerdict struct {
	skip             bool
	definition, base string
	why              string
}

// taskPaths decides whether a task with paths runs. Its base is the last
// commit on the ref where this task, as defined now, passed: a failed or
// skipped run is never a base, so a skip carries the last pass on. It runs
// unless git says that nothing its paths match changed since that base.
// Everything it can't tell runs the task: no earlier pass, no ledger, no
// git to ask, a base git can't compare with. A tag or a schedule runs every
// task.
func (e *Engine) taskPaths(ctx context.Context, req Request, nt config.NamedTask, dir string) pathsVerdict {
	v := pathsVerdict{definition: e.taskDefinition(nt, req.Pipeline)}
	if len(nt.Task.Paths) == 0 {
		return v
	}
	ran := func(why string) pathsVerdict {
		v.why = "ran: " + why
		return v
	}
	if req.Event != isolation.EventPush && req.Event != isolation.EventPullRequest {
		return ran("a " + req.Event.String() + " runs every task")
	}

	if e.Changes == nil || e.Store == nil {
		return ran("this box cannot tell what changed")
	}
	base, err := lastPass(e.Store, req.Repo, req.Ref, nt.Name, v.definition)
	switch {
	case err != nil:
		return ran("the ledger could not be read: " + err.Error())
	case base == "":
		return ran("no earlier pass of this task, as defined now, on " + req.Ref)
	}
	v.base = base
	changed, err := e.Changes.Since(ctx, dir, base, req.SHA)
	if err != nil {
		return ran("what changed since " + run.ShortSHA(base) + ", its last pass, can't be told: " + run.WithoutOutput(err))
	}
	for _, p := range changed {
		for _, pattern := range nt.Task.Paths {
			if pathglob.Match(pattern, p) {
				return ran(p + " changed since " + run.ShortSHA(base) + ", its last pass")
			}
		}
	}
	v.skip = true
	v.why = "skipped: nothing " + strings.Join(nt.Task.Paths, ", ") + " matches changed since " +
		run.ShortSHA(base) + ", where this task last passed"
	return v
}

// taskDefinition is what a pass of the task is remembered by: the task
// itself and everything else of kiln's that can change what it runs, the
// run's inputs (kiln's version, its tools and the whole plan, services
// included). "" when either can't be told; such a task always runs.
func (e *Engine) taskDefinition(nt config.NamedTask, p config.Pipeline) string {
	task, inputs := nt.Task.Definition(), e.Inputs(p)
	if task == "" || inputs == "" {
		return ""
	}
	return task + "-" + inputs
}

// lastPass is the newest commit on ref where the task named name, with
// this definition, ran and passed. A skipped task is never OK, and an
// empty definition, as in a record from before paths, never matches.
func lastPass(s ports.Ledger, repo, ref, name, definition string) (string, error) {
	if definition == "" {
		return "", nil
	}
	runs, err := s.List()
	if err != nil {
		return "", err
	}
	for _, r := range runs {
		if r.Ref != ref || r.Repo != repo {
			continue
		}
		for _, t := range r.Tasks {
			if t.Name == name && t.Definition == definition && t.OK {
				return r.SHA, nil
			}
		}
	}
	return "", nil
}

// DefaultKeepRuns is how many runs of retained task output are kept.
const DefaultKeepRuns = 20

// orDiscard keeps io.MultiWriter from panicking on a nil writer, which is what
// a caller with no terminal passes.
func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

func (e *Engine) persist(r *run.Run, log ports.Logger) {
	if err := e.Store.Save(r); err != nil {
		log.Warn("could not persist run", "err", err)
	}
}

// AlreadyBuilt reports whether a successful run already covers this SHA on
// this ref. Watch uses it to stay idempotent across ticks.
//
// Ref-scoped, not SHA-scoped: a tag pointing at an already-built branch head
// still needs its own run, because the tag routes to different steps and
// produces a different moving tag.
func AlreadyBuilt(s ports.Ledger, sha, ref string) bool {
	if s == nil {
		return false
	}
	prior, err := s.LastSuccess(sha, ref)
	return err == nil && prior != nil
}

// StaleAfter is how long an in-progress run may sit before a reader should
// treat it as abandoned. `kiln run` is a one-shot process, so a run left in a
// non-terminal phase means the process died.
const StaleAfter = 6 * time.Hour

// holdsPublishLock reports whether slot was admitted with the publish lock
// and still holds it.
func holdsPublishLock(slot ports.BuildSlot) bool {
	sc, ok := slot.(ports.StartChecks)
	return ok && sc.HoldsPublishLock()
}

// endStartChecks gives back the publish lock slot was admitted with, if any:
// the run's start checks are over.
func endStartChecks(slot ports.BuildSlot) {
	if sc, ok := slot.(ports.StartChecks); ok {
		sc.EndStartChecks()
	}
}

// reattestedNamed reports a note the verifier read as a re-attestation of
// a named source, or one that verified and is told as one: the
// re-attestation policy speaks for it. A note the verifier refused for
// any other reason, one it couldn't read included, keeps its own reason.
func reattestedNamed(v ports.ProvenanceResult) bool {
	return v.Reattested && (v.Skip() || v.ReattestedFrom != "")
}
