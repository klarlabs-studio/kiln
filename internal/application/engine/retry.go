package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"

	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// Verdict is what a watch tick should do with a discovered job.
type Verdict int

const (
	// Build means run it.
	Build Verdict = iota
	// Built means a successful run already covers this commit.
	Built
	// Backoff means it failed recently and is not due for another attempt.
	Backoff
	// Settled means the commit itself failed and nothing that could change
	// the outcome has changed since.
	Settled
	// Republish means the gate passed and only its note's publication
	// failed, under the same inputs: try Engine.Republish, which needs no
	// build slot, before the gate (#188).
	Republish
	// Stopped means the gate drove the machine past the oversubscription
	// threshold by itself and failed SelfOversubscribedLimit times in a row
	// for this commit under these inputs (#211). A retry would recreate the
	// load, so the watch loop waits for the commit or its inputs to change,
	// and rechecks daily like Settled in case the load was misread. The
	// owner can still run it by hand.
	Stopped
	// Exhausted means the commit failed EnvironmentRetryLimit times in a row
	// for the box's reasons under these inputs: a host that stays broken, a
	// machine that stays loaded, a tool still missing. The watch loop falls
	// back from the hourly backoff to the daily retry, like Settled, until
	// the commit or its inputs change (#303 review).
	Exhausted
	// AwaitStatement means the commit waits for its delivered statement, or
	// is red for one (ADR 0022): the watch loop asks Engine.StatementMoved,
	// one read of the remote's note, and builds only when it says so.
	AwaitStatement
)

// EnvironmentRetryLimit is how many failures in a row for the box's reasons,
// of one commit under the same inputs, the hourly backoff allows before the
// commit falls back to the daily retry: 15 and 30 minutes, then hourly, about
// four hours in all. What the box fixes in that time (a disk freed, Docker
// restarted) is retried soon; what it does not is not re-run every hour for
// as long as the commit stays open.
const EnvironmentRetryLimit = 6

// SelfOversubscribedLimit is how many inconclusive runs in a row of one
// commit, under the same inputs, whose load the gate drove itself, stop the
// automatic retries. One or two can be bad luck: other work that started
// alongside the gate looks the same. Three, 15 and 30 minutes apart on the
// backoff, is the gate. lexora ran 20 in 7 hours before this bound (#211).
const SelfOversubscribedLimit = 3

// SettledRetry is how long a commit that failed on its own merits waits when
// its inputs stay the same. Not forever: the verdict "this is the commit's
// fault" is only as good as the error it was read from, and a full disk can
// surface as an ordinary gate failure.
const SettledRetry = 24 * time.Hour

// RetryBase is the delay before a failed commit is tried again, doubling with
// each further failure.
const RetryBase = 15 * time.Minute

// RetryCap bounds the doubling. A commit that has failed all day is retried
// hourly rather than never: the cause is often outside the commit — a registry
// down, a dependency yanked, a toolchain the box was missing — and those get
// fixed without anybody pushing anything.
const RetryCap = time.Hour

// Decide says whether a tick should build a commit.
//
// This exists because of what a box does that CI does not: CI runs once per
// push, and a watch loop runs every few minutes forever. Without a backoff, a
// pull request whose gate fails is re-gated every tick for the rest of its
// life. Observed on the first real box: 222 runs, 205 of them failures,
// re-running `go test -race` across thirteen open pull requests every five
// minutes on somebody's laptop.
//
// Not "never retry", because a failure is not always about the commit. The
// delay doubles from fifteen minutes to an hour and stays there, so a genuine
// breakage settles into a heartbeat instead of a spin, and a transient one
// recovers on its own.
//
// That heartbeat is still a full re-run every hour for a commit whose own
// tests fail, which on a box with a few stale pull requests is most of its
// work. So a failure the commit caused waits for its inputs — the fingerprint
// from Engine.Inputs — to change, and rechecks daily in case it was misread.
func Decide(s ports.Ledger, sha, ref string, now time.Time, inputs string) (Verdict, time.Duration) {
	return decideRetry(s, sha, ref, now, inputs, true)
}

// DecideGate is Decide for a commit whose proof Republish refused: the gate
// is the only way left, on the backoff a provenance failure always had.
func DecideGate(s ports.Ledger, sha, ref string, now time.Time, inputs string) (Verdict, time.Duration) {
	return decideRetry(s, sha, ref, now, inputs, false)
}

func decideRetry(s ports.Ledger, sha, ref string, now time.Time, inputs string, mayRepublish bool) (Verdict, time.Duration) {
	if s == nil {
		return Build, 0
	}
	if AlreadyBuilt(s, sha, ref) {
		return Built, 0
	}

	failures, last, latest := failureHistory(s, sha, ref)
	if failures == 0 {
		return Build, 0
	}
	// Cancelled because its pull request head moved on (#245): nothing was
	// learnt about the commit, so nothing to back off from. This also skips
	// the backoff earlier failures of the same commit would have asked for:
	// a head that moved back to a commit that failed before builds at once.
	// Deliberate, and rare: the head was current again, so worth a run.
	if latest.Cause == run.CauseSuperseded {
		return Build, 0
	}
	// Waiting for its statement, or red for one (ADR 0022): what changes
	// the outcome is the remote's note, which only StatementMoved reads.
	if latest.Cause == run.CauseAwaitingStatement || latest.Cause == run.CauseStatement {
		return AwaitStatement, 0
	}

	if gateDrivenStreak(s, sha, ref, inputs, "") >= SelfOversubscribedLimit {
		if due := last.Add(SettledRetry); now.Before(due) {
			return Stopped, due.Sub(now)
		}
		return Build, 0
	}

	if environmentStreak(runsOf(s), sha, ref, inputs) >= EnvironmentRetryLimit {
		if due := last.Add(SettledRetry); now.Before(due) {
			return Exhausted, due.Sub(now)
		}
		return Build, 0
	}

	if latest.Cause == run.CauseCommit && latest.Inputs != "" {
		if latest.Inputs != inputs {
			return Build, 0
		}
		if due := last.Add(SettledRetry); now.Before(due) {
			return Settled, due.Sub(now)
		}
		return Build, 0
	}

	// A proof that only failed to publish is retried at once, by publishing
	// it: no gate. A republish that itself failed waits out the backoff like
	// any other attempt, so a remote that keeps refusing is not hammered.
	republish := mayRepublish && latest.Cause == run.CauseProvenance && latest.Inputs != "" &&
		latest.Inputs == inputs && latest.Note != "" && latest.RepublishRefused == ""
	if republish && !latest.Republished {
		return Republish, 0
	}

	delay := backoff(failures)
	if due := last.Add(delay); now.Before(due) {
		return Backoff, due.Sub(now)
	}
	if republish {
		return Republish, 0
	}
	return Build, 0
}

// backoff is 15m, 30m, 1h, 1h, …
func backoff(failures int) time.Duration {
	if failures < 1 {
		return 0
	}
	// 1<<62 nanoseconds is already centuries; the cap makes overflow
	// unreachable, and this keeps it unreachable if the cap ever moves.
	shift := min(failures-1, 20)
	delay := time.Duration(math.MaxInt64)
	if scaled := RetryBase << shift; scaled > 0 {
		delay = scaled
	}
	return min(delay, RetryCap)
}

// BoxFailures counts the runs of sha on ref that failed for the box's
// reasons: its environment or the publication of its proof, or a record too
// old to say. None once the commit succeeded. A commit its gate rejected is
// settled by the retry policy, not re-proved hourly, and a superseded run
// (#245) says nothing about the commit, so neither counts. The admission
// line uses it to put a head that keeps failing behind fresh work (#203).
// One scan of the ledger.
func BoxFailures(s ports.Ledger, sha, ref string) int {
	if s == nil {
		return 0
	}
	runs, err := s.List()
	if err != nil {
		return 0
	}
	n := 0
	for _, r := range runs {
		if r == nil || r.SHA != sha || r.Ref != ref {
			continue
		}
		if r.Phase == run.PhaseSucceeded {
			return 0
		}
		if r.Phase != run.PhaseFailed {
			continue
		}
		switch r.Cause {
		case run.CauseEnvironment, run.CauseProvenance, "":
			n++
		}
	}
	return n
}

// failureHistory counts consecutive failed runs for a commit and returns when
// the most recent one finished, and that run.
func failureHistory(s ports.Ledger, sha, ref string) (int, time.Time, *run.Run) {
	runs, err := s.List()
	if err != nil {
		return 0, time.Time{}, nil
	}

	var count int
	var last time.Time
	var latest *run.Run
	for _, r := range runs {
		if r == nil || r.SHA != sha || r.Ref != ref || r.Phase != run.PhaseFailed {
			continue
		}
		count++
		when := r.FinishedAt
		if when.IsZero() {
			when = r.StartedAt
		}
		if when.After(last) {
			last, latest = when, r
		}
	}
	return count, last, latest
}

// LatestFailed says whether the latest finished run of sha on ref failed: the
// only commit an operator's retry request may run again (ADR 0018). A commit
// whose latest run succeeded, or that never ran, has nothing to retry.
func LatestFailed(s ports.Ledger, sha, ref string) bool {
	var latest *run.Run
	for _, r := range runsOf(s) {
		if r == nil || r.SHA != sha || r.Ref != ref || !r.Phase.Terminal() {
			continue
		}
		if latest == nil || finished(r).After(finished(latest)) {
			latest = r
		}
	}
	return latest != nil && latest.Phase == run.PhaseFailed
}

// gateDrivenStreak counts the latest finished runs of sha on ref, newest
// first, that were inconclusive under load the gate drove itself under
// inputs, up to the first that was not. A run still in progress, and the run
// with id skip, are passed over.
func gateDrivenStreak(s ports.Ledger, sha, ref, inputs, skip string) int {
	if s == nil {
		return 0
	}
	runs, err := s.List()
	if err != nil {
		return 0
	}
	return streakIn(runs, sha, ref, inputs, skip)
}

func streakIn(runs []*run.Run, sha, ref, inputs, skip string) int {
	return countStreak(runs, sha, ref, inputs, skip, func(r *run.Run) bool { return r.Load != nil && r.Load.GateDriven })
}

// environmentStreak counts the latest runs in a row of sha on ref that failed
// for the box's reasons under inputs.
func environmentStreak(runs []*run.Run, sha, ref, inputs string) int {
	return countStreak(runs, sha, ref, inputs, "", func(r *run.Run) bool { return r.Cause == run.CauseEnvironment })
}

// runsOf is the ledger's runs, or none when it cannot be read.
func runsOf(s ports.Ledger) []*run.Run {
	runs, err := s.List()
	if err != nil {
		return nil
	}
	return runs
}

// countStreak counts the latest terminal runs in a row of sha on ref that
// failed under inputs and match counts.
func countStreak(runs []*run.Run, sha, ref, inputs, skip string, counts func(*run.Run) bool) int {
	var mine []*run.Run
	for _, r := range runs {
		if r != nil && r.SHA == sha && r.Ref == ref && r.ID != skip && r.Phase.Terminal() {
			mine = append(mine, r)
		}
	}
	slices.SortStableFunc(mine, func(a, b *run.Run) int { return finished(b).Compare(finished(a)) })
	n := 0
	for _, r := range mine {
		if r.Phase != run.PhaseFailed || !counts(r) || r.Inputs != inputs {
			break
		}
		n++
	}
	return n
}

// StoppedBySelfLoad lists the refs whose current head is paused because its
// gate oversubscribes the machine by itself: the latest run of the ref ended a
// streak of SelfOversubscribedLimit gate-driven inconclusives under inputs,
// the current fingerprint, less than SettledRetry before now (#211). A
// commit whose inputs have changed is not listed. An older head of a ref drops
// out only once the newer head has a run of its own, and a ref the watch loop
// stopped seeing (a closed pull request) only once its last run is
// SettledRetry old; until then both are still listed.
func StoppedBySelfLoad(s ports.Ledger, inputs string, now time.Time) []*run.Run {
	if s == nil {
		return nil
	}
	runs, err := s.List()
	if err != nil {
		return nil
	}
	latest := map[string]*run.Run{}
	var refs []string
	for _, r := range runs {
		if r == nil || !r.Phase.Terminal() {
			continue
		}
		prev, ok := latest[r.Ref]
		if !ok {
			refs = append(refs, r.Ref)
		}
		if !ok || finished(r).After(finished(prev)) {
			latest[r.Ref] = r
		}
	}
	var out []*run.Run
	for _, ref := range refs {
		r := latest[ref]
		if r.Load == nil || !r.Load.GateDriven || !now.Before(finished(r).Add(SettledRetry)) {
			continue
		}
		if streakIn(runs, r.SHA, ref, inputs, "") >= SelfOversubscribedLimit {
			out = append(out, r)
		}
	}
	return out
}

func finished(r *run.Run) time.Time {
	if r.FinishedAt.IsZero() {
		return r.StartedAt
	}
	return r.FinishedAt
}

// causeOf attributes a failure. Only errors that positively say the change was
// judged and rejected count against the commit; anything else, including what
// kiln cannot place, is the box's problem and keeps the hourly retry.
func causeOf(err error) run.Cause {
	switch {
	case errors.Is(err, ports.ErrProvenanceUnpublished),
		// The gate passed and its note is out; warden's status is not
		// (#355). Retried like an unpublished note, by a republish, once.
		errors.Is(err, ports.ErrStatusUnpublished):
		return run.CauseProvenance
	case errors.Is(err, ErrPhaseTimeout),
		errors.Is(err, ports.ErrOversubscribed),
		errors.Is(err, ports.ErrHostFailed),
		errors.Is(err, ports.ErrToolMissing),
		errors.Is(err, ports.ErrGateUnavailable),
		errors.Is(err, ports.ErrGateKilled):
		return run.CauseEnvironment
	case errors.Is(err, ErrAwaitingStatement):
		return run.CauseAwaitingStatement
	case errors.Is(err, ErrStatementRefused),
		errors.Is(err, ErrNoStatementArrived):
		return run.CauseStatement
	case errors.Is(err, ports.ErrGateFailed),
		errors.Is(err, ports.ErrTaskFailed),
		errors.Is(err, ErrForkStatement):
		return run.CauseCommit
	default:
		return run.CauseEnvironment
	}
}

// Inputs fingerprints what, besides the commit, decides a run's outcome: the
// kiln build, the tool versions and the pipeline. When it changes, a commit
// that failed on its own merits deserves another look.
func (e *Engine) Inputs(p config.Pipeline) string {
	// encoding/json sorts map keys, so the tool versions hash the same however
	// the map was built.
	b, err := json.Marshal(struct {
		Kiln     string
		Tools    map[string]string
		Pipeline config.Pipeline
	}{e.KilnVersion, e.ToolVersions, p})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// DescribeBackoff renders the wait for a log line, so an operator reading a
// quiet tick can tell "nothing to do" from "waiting before trying again".
func DescribeBackoff(d time.Duration) string {
	return fmt.Sprintf("retrying in %s", d.Round(time.Minute))
}

// AwaitsTheBox reports whether sha on ref is a commit a refusing box keeps
// from being built (#351): one never built here, or whose latest run
// failed for the box's reasons (the machine, the remote, a superseded
// head), so its next build is the box's to give once it runs again. A
// commit already built, or that failed on its own merits (its gate or
// tasks, or a gate that drove the load itself), is not: its own check
// stands, and a refusal's failed check would replace it for good, since
// the box does not build it again. A run in progress counts as neither.
//
// A ledger that cannot be read is an error, never "never built": the
// commit is then not told, and the next tick asks again.
func AwaitsTheBox(s ports.Ledger, sha, ref string) (bool, error) {
	if s == nil {
		return true, nil
	}
	runs, err := s.List()
	if err != nil {
		return false, fmt.Errorf("read the ledger for %s on %s: %w", run.ShortSHA(sha), ref, err)
	}
	var latest *run.Run
	for _, r := range runs {
		if r == nil || r.SHA != sha || r.Ref != ref {
			continue
		}
		if r.Phase == run.PhaseSucceeded {
			return false, nil
		}
		if r.Phase == run.PhaseFailed && (latest == nil || finished(r).After(finished(latest))) {
			latest = r
		}
	}
	switch {
	case latest == nil:
		return true, nil
	case latest.Cause == run.CauseCommit:
		return false, nil
	default:
		return latest.Load == nil || !latest.Load.GateDriven, nil
	}
}
