// Package run is the record of one Kiln invocation.
//
// Git is the desired state; this record is runtime only. Nothing here is
// authoritative about the repository — it exists so `kiln status` can answer
// "what happened last time" and so `kiln watch` can tell an already-built
// SHA from a new one. Losing the ledger costs a duplicate build, never
// correctness.
package run

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// Phase is where a run got to. The sequence is queued → isolating → proving →
// publishing → succeeded|failed; a run that skips publishing goes straight
// from proving to succeeded.
type Phase string

const (
	PhaseQueued     Phase = "queued"
	PhaseIsolating  Phase = "isolating"
	PhaseProving    Phase = "proving"
	PhasePublishing Phase = "publishing"
	PhaseTasks      Phase = "tasks"
	PhaseSucceeded  Phase = "succeeded"
	PhaseFailed     Phase = "failed"
)

// Terminal reports whether the phase is an end state.
func (p Phase) Terminal() bool { return p == PhaseSucceeded || p == PhaseFailed }

// Cause is whose fault a failed run was.
//
// It matters because a watch loop, unlike CI, sees the same commit again every
// tick. Re-running a commit that failed on its own merits changes nothing; a
// commit that failed because the box was broken may pass once the box is not.
type Cause string

const (
	// CauseCommit means the change itself did not pass: the gate rejected it
	// or a task exited non-zero.
	CauseCommit Cause = "commit"
	// CauseEnvironment means the box could not judge the change: a missing
	// toolchain, a held lock, a timeout, a registry or network failure.
	CauseEnvironment Cause = "environment"
	// CauseProvenance means the gate passed but its note did not reach the
	// remote, so nobody else can verify the commit and the gate's status was
	// never posted. Retried at once by publishing the note the box holds, when
	// that note is a trusted proof of this commit under the same inputs
	// (#188); otherwise like an environment failure, by re-running the gate.
	CauseProvenance Cause = "provenance"
	// CauseSuperseded is a pull request run cancelled because its head
	// moved on: the remote no longer asks for this commit, and nothing is
	// said about it (#245).
	CauseSuperseded Cause = "superseded"
	// CauseAwaitingStatement is a commit built from a delivered statement
	// (ADR 0022) whose statement has not arrived yet: nothing is said about
	// the commit, and the next tick asks again, up to the box's wait.
	CauseAwaitingStatement Cause = "awaiting-statement"
	// CauseStatement is a commit whose delivered statement did not count,
	// or never arrived within the box's wait: red, and judged again as soon
	// as the remote's note for it is another object (StatementNote).
	CauseStatement Cause = "statement"
)

// GateStatus is warden's commit status for a commit as the forge showed it
// right after a gate that passed (#343).
type GateStatus string

const (
	// GateStatusSuccess is the status a passing gate posts.
	GateStatusSuccess GateStatus = "success"
	// GateStatusMissing is no status under warden's context at all: the
	// case warden ADR 0015 asks to count, which otherwise only shows as a
	// pull request that waits.
	GateStatusMissing GateStatus = "missing"
	// GateStatusPending is a status warden posts on purpose for a partial
	// (affected-scope) gate, which must not satisfy a required check. It
	// is not missing.
	GateStatusPending GateStatus = "pending"
	// GateStatusFailure and GateStatusError are those states.
	GateStatusFailure GateStatus = "failure"
	GateStatusError   GateStatus = "error"
	// GateStatusUnknown is a status kiln could not read: no forge, no
	// permission, the forge not answering. Never counted as missing.
	GateStatusUnknown GateStatus = "unknown"
)

// Run is one execution of the engine.
//
// The JSON tags are a stored format: `.kiln/state.json` written by one version
// is read by the next, so fields are added, never renamed.
type Run struct {
	ID    string `json:"id"`
	SHA   string `json:"sha"`
	Ref   string `json:"ref,omitempty"`
	Event string `json:"event"`
	Fork  bool   `json:"fork"`
	Repo  string `json:"repo,omitempty"`
	Phase Phase  `json:"phase"`

	// Skipped records that a trusted warden note stood in for the re-prove.
	// It is part of the provenance story, not a performance note: an auditor
	// reading the ledger needs to know which runs executed the checks and
	// which inherited them.
	Skipped bool `json:"skipped"`

	// Republished records a run that ran no gate and published the signed
	// note an earlier run of the same commit and inputs had left on the box
	// (#188). Skipped is set beside it: the checks were inherited.
	Republished bool `json:"republished,omitempty"`

	// ProvenBy is the commit whose proof stood in for this run's gate when
	// it is another commit with the same tree: a tree-keyed reuse (#191).
	// Skipped is set beside it. Empty when the commit's own note did, or
	// when the gate ran.
	ProvenBy string `json:"proven_by,omitempty"`

	// SameTree is ADR 0021's dry count for a trusted push to the watched
	// branch that ran its gate: whether its same-tree parent's proof would
	// have stood in for it, and if not, which condition stopped it. A count
	// only: it never changed what the run did. Nil for every other run.
	SameTree *SameTreeCount `json:"same_tree,omitempty"`

	// Reattested is what a box under KILN_REATTESTED=compare made of the
	// remote's re-attested note for a trusted push to the watched branch,
	// beside its own full gate. A record only: the gate decided the run.
	Reattested *ReattestedNote `json:"reattested,omitempty"`

	// Note is the object id of the warden note this run's gate wrote, when
	// the note did not reach the remote: a republish pushes this note and no
	// other (#188).
	Note string `json:"note,omitempty"`

	// ProofNote is the warden note object this run's proof of its own commit
	// stands on: the note a skip verified, or the one confirmed after its
	// gate. Empty for a tree-keyed reuse, whose proof is another commit's,
	// and for a run with no note to stand on (#242).
	ProofNote string `json:"proof_note,omitempty"`

	// SourceNote is the note object the source summary attached to this
	// run's artifacts was made from: ProofNote, read back from the
	// repository warden attested in. Empty when none was attached (#242).
	SourceNote string `json:"source_note,omitempty"`

	// RepublishRefused says why this failed run's note may not be
	// republished, once Republish has found it so. Its retry is a gate.
	RepublishRefused string `json:"republish_refused,omitempty"`

	// Timing splits the run's wall time, so a slow result can be read as a
	// queue, a gate or a publication problem (#188). Nil on older runs.
	Timing *Timing `json:"timing,omitempty"`

	// Artifacts are what the run published. A single commit routinely yields
	// several — an image RollOps deploys and the release binaries a human
	// downloads — so this is a list even when it usually holds one.
	Artifacts []Artifact `json:"artifacts,omitempty"`
	// ReplaceUnproven is --replace-unproven as the operator typed it for this
	// run (#374): each image@digest it allowed to be rebuilt. Each rebuilt
	// image's own entry names the digest it replaced.
	OperatorReplaceUnproven []string `json:"replace_unproven,omitempty"`

	// Digest and Tags mirror the first image artifact.
	//
	// They are redundant with Artifacts and kept anyway: a ledger written by
	// an earlier kiln has them and nothing else, and `kiln status --json` is
	// something people script against. Removing them would break both for no
	// gain.
	Digest string   `json:"digest,omitempty"`
	Tags   []string `json:"tags,omitempty"`

	// Tasks are the automations this run executed, in the order they ran.
	Tasks []Task `json:"tasks,omitempty"`

	// Error is the failure message, empty on success. It is a string rather
	// than an error so the record round-trips through JSON unchanged.
	Error string `json:"error,omitempty"`

	// Cause says whose failure this was, which decides when it is worth
	// trying again. Empty on success, and on runs recorded by an older kiln.
	Cause Cause `json:"cause,omitempty"`
	// AwaitingSince is when this commit on this ref first waited for its
	// statement (RFC 3339), carried on by every run that waits again: the
	// wait is bounded from it.
	AwaitingSince string `json:"awaiting_since,omitempty"`
	// StatementNote is the note object a run built from statements judged
	// for the commit, "" for none: the commit is judged again only once the
	// remote's note is another.
	StatementNote string `json:"statement_note,omitempty"`
	// StatementBasis fingerprints what that judgment rested on: the run's
	// inputs and the box's keys, retired keys and minimum, as a hash and
	// never a key. Another basis means judge again.
	StatementBasis string `json:"statement_basis,omitempty"`
	// StatementRetryAt is when a statement refused only for now (its run
	// ends in the future) is asked again (RFC 3339).
	StatementRetryAt string `json:"statement_retry_at,omitempty"`

	// Trigger is why this attempt ran, apart from how it ended (#192): a
	// commit can fail again on a retry that was meant to fix it. Empty in
	// ledgers from before it was recorded. It is read from the ledger, which
	// keeps the newest store.MaxRuns runs: a commit whose earlier runs were
	// trimmed reads as TriggerFirst.
	Trigger Trigger `json:"trigger,omitempty"`
	// Retry is the operator's request this run answered (kiln retry, ADR
	// 0018); nil for every other run.
	Retry *RetryRequest `json:"retry,omitempty"`
	// Attempt counts this commit's attempts on this ref, this one included,
	// among the runs the ledger still holds: after trimming it is low.
	Attempt int `json:"attempt,omitempty"`

	// Inputs fingerprints everything outside the commit that shaped the
	// result: the kiln build, the tool versions and the pipeline. A commit
	// that failed on its own merits is retried when this changes.
	Inputs string `json:"inputs,omitempty"`
	// Pipeline is the plan that governed the run and why (ADR 0009). A
	// release built with the operator's own plan says so here.
	Pipeline *PipelineSource `json:"pipeline,omitempty"`

	// GateStatus is what the forge showed for warden's own commit status
	// after this run's gate ran and passed, in a repository whose warden
	// config turns that status on (#343, warden ADR 0015 §1). It records,
	// and never changes the run's verdict. Empty when it was not looked
	// for: no gate ran, a fork, the status is not on, or an older kiln.
	GateStatus GateStatus `json:"gate_status,omitempty"`

	// Load is the machine's load around a gate whose result was inconclusive
	// because the machine was oversubscribed. Nil otherwise.
	Load *Load `json:"load,omitempty"`

	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
}

// Load is the machine's load per core around one gate (#211).
type Load struct {
	// Start is the reading when the gate started.
	Start float64 `json:"start"`
	// Peak is the highest reading while it ran.
	Peak float64 `json:"peak"`
	// GateShare is the share of the machine's CPU the gate's own process
	// tree used over the gate: 1.0 is every core, all the gate's. Zero when
	// it could not be read.
	GateShare float64 `json:"gate_share,omitempty"`
	// GateDriven says the gate itself drove the load: the machine was below
	// the oversubscription threshold when the gate started, and the gate's
	// own processes used at least half its CPU. One such run is retried like
	// any other inconclusive; only a run of them on one commit pauses the
	// retries.
	GateDriven bool `json:"gate_driven,omitempty"`
}

// Timing is where a run's time went, as Go durations. A phase the run did
// not reach is empty.
type Timing struct {
	// Discovered is when the box first found this commit of this ref
	// eligible to build, across deferrals and earlier attempts, as RFC 3339:
	// where the time to a result is measured from (#192). Empty on runs not
	// discovered by a watch, and on older ledgers.
	Discovered string `json:"discovered,omitempty"`
	// Queue is the wait for a build slot and the machine's load before the
	// run started.
	Queue string `json:"queue,omitempty"`
	// LoadWait and SlotWait split Queue: the time charged to the machine's
	// load, and to a build slot and the builds ahead in line (#182, #192).
	LoadWait string `json:"load_wait,omitempty"`
	SlotWait string `json:"slot_wait,omitempty"`
	// Gate is the gate itself: all of the phases below, from the checkout
	// to the worktree's removal.
	Gate string `json:"gate,omitempty"`
	// Checkout, Materialize, Setup, Warden and Cleanup split Gate (#192):
	// making the worktree at the commit, carrying dependencies into it,
	// prove.setup, warden itself (and the scanner after it), and removing
	// the worktree. A phase that did not run is empty, as are runs from
	// before they were recorded.
	Checkout    string `json:"checkout,omitempty"`
	Materialize string `json:"materialize,omitempty"`
	Setup       string `json:"setup,omitempty"`
	Warden      string `json:"warden,omitempty"`
	Cleanup     string `json:"cleanup,omitempty"`
	// Publication is pushing the proof note and confirming it on the remote.
	Publication string `json:"publication,omitempty"`
	// Status is posting the prove check's result: the required status a
	// result is measured to, apart from the note (#192).
	Status string `json:"status,omitempty"`
	// Steps and Batches are warden's own timing of the gate's steps and
	// scheduled batches (warden.timings/v1, #192), as kiln accepted them:
	// names that are plain words, durations within the Warden phase. Empty
	// when warden recorded none or kiln dropped the document.
	Steps   []StepTiming  `json:"steps,omitempty"`
	Batches []BatchTiming `json:"batches,omitempty"`
	// StepsUntrusted marks Steps reported by a run without secrets (a
	// fork's): its gate could have written any figures, so the default step
	// statistics leave it out (#192 review).
	StepsUntrusted bool `json:"steps_untrusted,omitempty"`
	// StepsGate is the gate's own verdict, from warden's exit, never from
	// the document: passed, failed, or inconclusive (no verdict: a held
	// lock, a missing tool, a cancelled or timed-out run). The run's phase
	// is not it: a gate that passed before a failed build is a failed run
	// and a passed gate (#331 review).
	StepsGate string `json:"steps_gate,omitempty"`
	// PeakRSS is the gate's peak resident memory in bytes (#192): the
	// largest of warden and the processes it waited for, as the kernel
	// accounted it, not the sum of the tree, and without containers a
	// daemon ran. Zero when unknown, as for runs from before it was kept.
	// On Linux a figure near kiln's own memory is "at most": the kernel
	// starts it at what kiln held when it started the gate.
	PeakRSS int64 `json:"peak_rss,omitempty"`
	// PeakRSSUntrusted marks a figure from a run without secrets (a fork's):
	// its gate chose how much memory to use, so the statistics keep it apart.
	PeakRSSUntrusted bool `json:"peak_rss_untrusted,omitempty"`
}

// StepUnknown is a step's status or outcome when warden wrote a word kiln
// does not know (a later warden's): kept as unknown, never read as passed.
const StepUnknown = "unknown"

// StepTiming is one gate step as warden timed it (#192).
type StepTiming struct {
	Step  string `json:"step"`
	Batch int    `json:"batch"`
	// Status is pass, fail, needs_approval, not_run, error, advisory (#358)
	// or timed_out (warden ADR 0019); StepUnknown for a word kiln does not
	// know, empty in a record from before that.
	Status string `json:"status"`
	// Outcome is executed, cached, predicted, skipped or advisory; empty
	// for a step that did not run; StepUnknown for a word kiln does not know.
	Outcome string `json:"outcome,omitempty"`
	// DurationMS is nil for a step that did not run; zero is a real
	// measurement (a cache hit).
	DurationMS *int64 `json:"duration_ms,omitempty"`
}

// BatchTiming is one scheduled batch's span, its setup included (#192).
type BatchTiming struct {
	Index      int   `json:"index"`
	Parallel   bool  `json:"parallel,omitempty"`
	DurationMS int64 `json:"duration_ms"`
}

// Trigger is why a run ran (#192).
type Trigger string

// The triggers a run records. A retry names whose failure it follows, which
// is what decided when it ran (engine.Decide).
const (
	// TriggerFirst is a commit's first attempt on its ref.
	TriggerFirst Trigger = "first"
	// TriggerRetryCommit follows the commit's own failure, under the same
	// inputs: the daily recheck.
	TriggerRetryCommit Trigger = "retry_commit"
	// TriggerInputsChanged follows the commit's own failure after kiln,
	// its tools or the pipeline changed.
	TriggerInputsChanged Trigger = "inputs_changed"
	// TriggerRetryEnvironment follows a failure of the box's.
	TriggerRetryEnvironment Trigger = "retry_environment"
	// TriggerRetryProvenance follows a proof that was not published.
	TriggerRetryProvenance Trigger = "retry_provenance"
	// TriggerAfterSuperseded is a head that came back after its run was
	// cancelled for a newer one.
	TriggerAfterSuperseded Trigger = "after_superseded"
	// TriggerRetry follows a failure recorded without a cause (an older
	// ledger).
	TriggerRetry Trigger = "retry"
	// TriggerAgain is a commit run again after it succeeded.
	TriggerAgain Trigger = "again"
	// TriggerByHand is `kiln run`, or an agent's kiln_run.
	TriggerByHand Trigger = "by_hand"
	// TriggerRepublish publishes a retained proof without a gate (#188).
	TriggerRepublish Trigger = "republish"
	// TriggerRequested is a run the operator asked for with kiln retry
	// (ADR 0018).
	TriggerRequested Trigger = "requested"
	// TriggerScheduled is a scheduled task run (#196).
	TriggerScheduled Trigger = "scheduled"
)

// Task is one automation the run executed.
//
// Recorded separately from Artifacts, and deliberately with no digest or
// signature field: a task produces nothing anyone verifies later, and giving
// its record the same shape as an artifact's would invite exactly that
// confusion.
type Task struct {
	Name string `json:"name"`
	OK   bool   `json:"ok"`
	// Tolerated records that the task failed and the pipeline accepted it.
	Tolerated bool `json:"tolerated,omitempty"`
	// NotApplicable records that the commit predates a file the task runs, so
	// the task did not run and the run did not count it as a failure. OK is
	// false alongside it: a reader of the ledger must not see "passed" for
	// something that never executed.
	NotApplicable bool   `json:"not_applicable,omitempty"`
	Duration      string `json:"duration,omitempty"`
	// Definition is the task's definition when it ran (config.Task
	// Definition): a pass counts as a task's base only for the same one.
	Definition string `json:"definition,omitempty"`
	// Skipped records a task its paths skipped (#400): nothing it is about
	// changed since Base, the last commit on the ref where it passed. OK is
	// false alongside it, as for NotApplicable.
	Skipped bool `json:"skipped,omitempty"`
	// Base is the commit a task with paths compared this one with.
	Base string `json:"base,omitempty"`
	// Why says why a task with paths ran or was skipped.
	Why string `json:"why,omitempty"`
}

// Artifact is one thing a run published.
type Artifact struct {
	// Kind is image or binaries.
	Kind string `json:"kind"`
	// Reference names exactly this artifact: image@digest, or a release tag.
	Reference string `json:"reference"`
	// Digest is the content identity — the registry digest for an image, the
	// checksum manifest's digest for a release.
	Digest string `json:"digest"`
	// Names are the image tags, or the files in the release.
	Names []string `json:"names,omitempty"`
	// Signed records whether a signature was produced. False on a dry run.
	Signed bool `json:"signed"`
	// Attested records whether SLSA provenance was attached. A signature says
	// somebody vouched for these bytes; provenance says where they came from.
	Attested bool `json:"attested"`
	// Reused is an image a completed release found published with its proof
	// and left as it was (#374): not built, signed or attested by this run.
	Reused bool `json:"reused,omitempty"`
	// Replaced is the digest a half image's tags named before this run
	// rebuilt it (--replace-unproven).
	Replaced string `json:"replaced,omitempty"`
}

// AddArtifact records a published artifact, keeping the legacy Digest/Tags
// fields pointed at the first image so older readers still see something true.
func (r *Run) AddArtifact(a Artifact) {
	r.Artifacts = append(r.Artifacts, a)
	if a.Kind == "image" && r.Digest == "" {
		r.Digest = a.Digest
		r.Tags = a.Names
	}
}

// New starts a run in the queued phase with a fresh id.
func New(sha, ref, event string, fork bool, repo string) *Run {
	return &Run{
		ID:        NewID(time.Now().UTC()),
		SHA:       sha,
		Ref:       ref,
		Event:     event,
		Fork:      fork,
		Repo:      repo,
		Phase:     PhaseQueued,
		StartedAt: time.Now().UTC(),
	}
}

// NewID builds a sortable, collision-resistant run id: a UTC timestamp so ids
// order lexically the way runs order in time, plus random bytes so two runs
// started in the same second on the same box do not collide.
func NewID(at time.Time) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail in practice, and a run id is not a secret;
		// a degraded but unique-enough id beats aborting a build.
		return fmt.Sprintf("run-%s-%09d", at.Format("20060102T150405Z"), at.Nanosecond())
	}
	return fmt.Sprintf("run-%s-%s", at.Format("20060102T150405Z"), hex.EncodeToString(b[:]))
}

// Succeed closes the run as successful.
func (r *Run) Succeed() {
	r.Phase = PhaseSucceeded
	r.Error = ""
	r.FinishedAt = time.Now().UTC()
}

// Fail closes the run with a reason. A nil error still fails the run — with a
// placeholder message — because a failed run with no explanation would be
// indistinguishable from a successful one in the ledger.
func (r *Run) Fail(err error) {
	r.Phase = PhaseFailed
	if err != nil {
		r.Error = ledgerMessage(err)
	} else if r.Error == "" {
		r.Error = "failed"
	}
	r.FinishedAt = time.Now().UTC()
}

// summarizable is an error that can render itself without the output of the
// command it describes.
//
// Declared structurally, as a shape rather than a named type, because the
// domain imports nothing: the errors that satisfy it are built in
// infrastructure, and this package must not know that.
type summarizable interface {
	error
	// Summary is the failure without the subprocess's own words.
	Summary() string
}

// ledgerMessage renders err for the run record: WithoutOutput.
//
// The ledger is a git-tracked file that keeps one error string per failed run,
// forever. Storing err.Error() put whatever the failing command printed into
// it — up to five lines of arbitrary stderr, from any tool kiln shells out to.
// That is how cosign key material reached .kiln/state.json (#56), and the same
// shape would carry a registry token out of a docker error or a connection
// string out of a migration.
//
// Nothing diagnostic is lost. Commands stream their output to the run's writer
// as they go, so the detail is already in the log the operator reads. What the
// ledger keeps is what kiln concluded: which command failed, and how.
func ledgerMessage(err error) string { return WithoutOutput(err) }

// WithoutOutput is err's text with every failed command's output taken out:
// each command it wraps, however deep and however many (errors.Join, %w
// twice), is named by its Summary instead. It is what kiln may keep or
// publish of an error, in the ledger and in a check (#56, #307); the output
// itself streams to the run's log as the command runs.
//
// The text is kiln's own words around each command. Where a wrapping did not
// embed a command's text verbatim, or repeated its output as plain text after
// it, the outer text cannot be trusted to be free of the output, and only the
// commands' summaries are kept.
func WithoutOutput(err error) string {
	if err == nil {
		return ""
	}
	cmds := commandsIn(err)
	msg := err.Error()
	for _, c := range cmds {
		detailed, summary := c.Error(), c.Summary()
		if detailed == summary {
			continue
		}
		if !strings.Contains(msg, detailed) {
			return summariesOf(cmds)
		}
		msg = strings.ReplaceAll(msg, detailed, summary)
	}
	for _, c := range cmds {
		if out := outputOf(c); out != "" && strings.Contains(msg, out) {
			return summariesOf(cmds)
		}
	}
	return msg
}

// commandsIn is every failed command err wraps, outermost first, each once.
// A command is not looked into: what it wraps is part of its own text.
func commandsIn(err error) []summarizable {
	var found []summarizable
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		if s, ok := e.(summarizable); ok {
			// By its words, not by ==: an error type need not be comparable.
			for _, f := range found {
				if f.Error() == s.Error() && f.Summary() == s.Summary() {
					return
				}
			}
			found = append(found, s)
			return
		}
		switch u := e.(type) {
		case interface{ Unwrap() []error }:
			for _, inner := range u.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(u.Unwrap())
		}
	}
	walk(err)
	return found
}

// outputOf is the part of a command's text that is its output: what follows
// its summary. "" when the text does not start with the summary.
func outputOf(c summarizable) string {
	rest, ok := strings.CutPrefix(c.Error(), c.Summary())
	if !ok {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(rest, ":"))
}

// summariesOf joins the commands' summaries, the part of each known to be
// free of output.
func summariesOf(cmds []summarizable) string {
	parts := make([]string, 0, len(cmds))
	for _, c := range cmds {
		parts = append(parts, c.Summary())
	}
	return strings.Join(parts, "; ")
}

// Duration is how long the run took; for an open run, how long it has been
// running.
func (r *Run) Duration() time.Duration {
	if r.FinishedAt.IsZero() {
		return time.Since(r.StartedAt)
	}
	return r.FinishedAt.Sub(r.StartedAt)
}

// ShortSHA is the seven-character form used in tags and log lines.
func ShortSHA(sha string) string {
	if len(sha) <= 7 {
		return sha
	}
	return sha[:7]
}

// Clone returns a deep copy. Stores hand out clones so a caller mutating a
// returned run cannot corrupt the ledger it came from.
func (r *Run) Clone() *Run {
	if r == nil {
		return nil
	}
	cp := *r
	if r.Tags != nil {
		cp.Tags = append([]string(nil), r.Tags...)
	}
	if r.Tasks != nil {
		cp.Tasks = append([]Task(nil), r.Tasks...)
	}
	if r.OperatorReplaceUnproven != nil {
		cp.OperatorReplaceUnproven = append([]string(nil), r.OperatorReplaceUnproven...)
	}
	if r.Artifacts != nil {
		cp.Artifacts = make([]Artifact, len(r.Artifacts))
		for i, a := range r.Artifacts {
			cp.Artifacts[i] = a
			if a.Names != nil {
				cp.Artifacts[i].Names = append([]string(nil), a.Names...)
			}
		}
	}
	return &cp
}

// RetryRequest is an operator's request to run one commit of one repository
// again now (kiln retry, ADR 0018). UID is the owner of the request file as
// the box read it, never what the file says.
type RetryRequest struct {
	ID          string    `json:"id"`
	Repository  string    `json:"repository"`
	Commit      string    `json:"commit"`
	Reason      string    `json:"reason,omitempty"`
	RequestedAt time.Time `json:"requested_at"`
	UID         int       `json:"uid"`
}

// PipelineSource is the plan that governed a run.
type PipelineSource struct {
	// From is "commit <sha>", or "box checkout at <sha>[+dirty]", or "box
	// checkout" for a file named with --pipeline.
	From string `json:"from"`
	Why  string `json:"why"`
	// Operator marks a release (a tag) built with the operator's own plan
	// (KILN_PIPELINE_FROM=operator or --pipeline) rather than its commit's.
	Operator bool `json:"operator,omitempty"`
	// Folder and Commit say where that plan was read: the checkout's folder
	// or the named file, and the checkout's HEAD.
	Folder string `json:"folder,omitempty"`
	Commit string `json:"commit,omitempty"`
}

// SameTreeCount is one run's entry in ADR 0021's dry count.
type SameTreeCount struct {
	// Parent is the parent with this commit's tree, when there is one.
	Parent string `json:"parent,omitempty"`
	// Would reports that the conditions kiln can check today held: 1 to 4
	// and 7. Unrecorded names the ones the proof does not record yet.
	Would bool `json:"would_reuse"`
	// StoppedBy is the first condition that failed; 0 when Would.
	StoppedBy int `json:"stopped_by,omitempty"`
	// Reason says why StoppedBy failed.
	Reason string `json:"reason,omitempty"`
	// Unrecorded are the conditions the parent's proof carries no record
	// for (ADR 0021: 5, the policy fingerprint; 6, platform and tools).
	Unrecorded []int `json:"unrecorded,omitempty"`
}

// ReattestedNote is a re-attested note judged beside a full gate.
type ReattestedNote struct {
	// Note is the remote's note object.
	Note string `json:"note"`
	// From is the commit the note carries the proof of, "" when unread.
	From string `json:"from,omitempty"`
	// Verified says the note verified as a signed re-attestation, whatever
	// else kept it from standing in.
	Verified bool `json:"verified"`
	// Accepted says the note would have stood in for the gate.
	Accepted bool `json:"accepted"`
	// Reason says why, or why not.
	Reason string `json:"reason"`
}
