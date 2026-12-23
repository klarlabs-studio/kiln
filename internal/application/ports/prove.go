package ports

import (
	"context"
	"errors"
	"io"
	"time"

	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// ProveRequest is one prove invocation.
type ProveRequest struct {
	// RepoDir is the repository to check the commit out of.
	RepoDir string
	// SHA is the commit to gate.
	SHA string
	// Policy decides whether the gate sees the operator's secrets.
	Policy isolation.Policy
	// Nox runs the optional scanner after the gate passes.
	Nox bool
	// Materialize names gitignored directories the gate needs, carried from
	// the clone into the worktree. Policy decides how much of it crosses.
	Materialize []string
	// Setup is a shell script run in the worktree before the gate, under the
	// gate's environment — installing the commit's own dependencies, say.
	// Empty runs nothing.
	Setup string
	// Output, when set, receives the gate's live stdout/stderr so an operator
	// watching `kiln run` sees progress rather than a long silence.
	Output io.Writer
	// ServiceEnv carries the addresses of the run's service containers. The
	// gate is usually what needs them — a test suite talking to the database
	// beside it — so they have to survive the environment scrubbing below.
	ServiceEnv []string
	// TreeRunner, when set, asks warden to record a tree-scoped proof bound
	// to this runner identity (#191). Honoured only for a trusted head: a
	// fork's run never records one, whatever the request says.
	TreeRunner string
	// Phases, when set, receives how long each phase of the prove took
	// (#192). A phase that did not run stays zero.
	Phases *ProvePhases
	// Note, when set, receives the note a gate that ran in a repository of
	// its own holds for the commit after it passed (#345). That repository
	// goes with the run, so the note leaves it as bytes, and reaches the
	// clone only through the engine's verification: never by a fetch of its
	// refs or objects.
	Note *GateNote
}

// ProvePhases splits a prove's time by where it went (#192).
type ProvePhases struct {
	// Checkout is making the disposable worktree at the commit.
	Checkout time.Duration
	// Materialize is carrying the clone's gitignored dependencies in.
	Materialize time.Duration
	// Setup is prove.setup.
	Setup time.Duration
	// Warden is the gate itself, and the scanner after it when enabled.
	Warden time.Duration
	// Cleanup is removing the worktree.
	Cleanup time.Duration
	// Steps and Batches are warden's own timing of the gate (#192), as
	// kiln accepted it; empty when warden recorded none or kiln dropped
	// it, which StepsDropped then says, in kiln's words. They never
	// change the gate's result.
	Steps        []run.StepTiming
	Batches      []run.BatchTiming
	StepsDropped string
	// StepsUntrusted: a run without secrets reported them (#192 review).
	StepsUntrusted bool
	// StepsGate is the gate's verdict as warden's exit gave it: passed,
	// failed or inconclusive (run.Timing.StepsGate).
	StepsGate string
	// PeakRSS is warden's peak resident memory in bytes, the largest of it
	// and the descendants it waited for (execx.Result.PeakRSS, #192); zero
	// when unknown. PeakRSSUntrusted: a run without secrets reported it.
	PeakRSS          int64
	PeakRSSUntrusted bool
}

// Prover gates a commit.
type Prover interface {
	Prove(ctx context.Context, req ProveRequest) error
}

// ProveFunc adapts a function to the Prover interface, for tests and for the dry
// surfaces that report a plan without gating anything.
type ProveFunc func(ctx context.Context, req ProveRequest) error

func (f ProveFunc) Prove(ctx context.Context, req ProveRequest) error { return f(ctx, req) }

// ErrGateFailed reports that the gate ran and rejected the commit. It is
// distinct from an infrastructure failure so the Check summary can say
// "your change did not pass" rather than "kiln broke".
var ErrGateFailed = errors.New("warden gate failed")

// ErrToolMissing reports that a step's toolchain or dependencies are not
// installed, so the gate never ran. Warden exits 78 (EX_CONFIG) for this.
//
// It is not a gate failure and must never be reported as one: saying "your
// change did not pass" when nothing looked at the change is the one direction
// this error must not go. A real box posted exactly that on a healthy main.
var ErrToolMissing = errors.New("gate could not run: toolchain or dependencies missing")

// ErrGatePassedUnpublished reports that the gate ran and passed, but warden
// could not publish its note. Warden exits 4 for this (since 0.33.1).
//
// Not a verdict on its own. Where a note is expected on a remote it becomes
// ErrProvenanceUnpublished, the #79 failure; where none is — a fork's gate,
// which has nothing to push with, or a checkout with no remote at all — the
// gate simply passed. The engine decides, because only it knows which.
var ErrGatePassedUnpublished = errors.New("gate passed, but warden could not publish its note")

// ErrGateUnavailable reports that another process held a machine-global lock
// until the wait budget ran out. Warden exits 75 (EX_TEMPFAIL) for this.
//
// Also not a gate failure: nothing is wrong with the change and nothing is
// missing from the box, so the honest answer is "not yet".
var ErrGateUnavailable = errors.New("gate could not run: another process holds the lock")

// ErrGateKilled reports a warden ended by a signal kiln did not send (the
// out-of-memory killer, macOS jetsam, an operator's kill, a gate's own step
// killing its parent) before it reached a verdict (#332). Like the other
// results without a verdict it is never a pass and never the commit's: the
// box retries it as a box failure, under the same bound.
var ErrGateKilled = errors.New("gate inconclusive: warden was killed before it reached a verdict")

// GateNote is the note a gate left for the commit in its own repository, as
// bytes read inside the run's confinement: at most MaxGateNote of them.
// Held is false when that repository holds no note for the commit. Err is
// set when it could not be read, in kiln's own words.
type GateNote struct {
	Held bool
	Blob []byte
	Err  error
}

// MaxGateNote bounds the note a gate hands over: a warden note is a few
// kilobytes.
const MaxGateNote = 1 << 20

// NoteAdopter puts a note a gate handed over into the box's clone (#345).
type NoteAdopter interface {
	// StoreNote writes blob into repoDir's objects as a blob, and returns
	// its object id: the id of those bytes, computed by kiln's git.
	StoreNote(ctx context.Context, repoDir string, blob []byte) (string, error)
	// AdoptNote makes the stored object note the box's note for sha.
	AdoptNote(ctx context.Context, repoDir, sha, note string) error
}
