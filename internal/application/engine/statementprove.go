package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// DefaultStatementWait is how long a commit waits for its statement when
// the box sets no KILN_STATEMENT_WAIT.
const DefaultStatementWait = 24 * time.Hour

var (
	// ErrAwaitingStatement is a commit whose statement has not arrived: not
	// its failure. Its check stays in progress and the next tick asks again.
	ErrAwaitingStatement = errors.New("waiting for a source proof")
	// ErrNoStatementArrived is a commit whose statement did not arrive
	// within the box's wait: it fails, and settles like any failure.
	ErrNoStatementArrived = errors.New("no source proof arrived")
	// ErrStatementRefused is a statement that arrived and does not stand:
	// red at once, and judged again when the remote's note changes.
	ErrStatementRefused = errors.New("source proof refused")
	// ErrForkStatement is a fork's pull request on a plan built from
	// statements: never built, whatever note it has.
	ErrForkStatement = errors.New("a fork's pull request is never built from a statement")
)

// proveFromStatement builds a commit from its delivered statement (ADR
// 0022, step 2): the box's note for it, as that exact object, checked by
// kiln and held by the remote. No gate runs on the box, ever: a commit with
// no statement waits for one, and one whose statement does not stand fails.
func (e *Engine) proveFromStatement(
	ctx context.Context, req Request, r *run.Run, policy isolation.Policy, log ports.Logger,
) (ports.ProvenanceResult, error) {
	held, err := e.heldProveCheck(req)
	if err != nil {
		// The ledger says which check the commit holds: unread, no check
		// is said on, and the run is the box's failure.
		return ports.ProvenanceResult{}, fmt.Errorf("the box could not read which prove check the commit holds: %w", err)
	}
	verdict, err := e.statementVerdict(ctx, req, r, policy)
	if errors.Is(err, ErrAwaitingStatement) {
		err = e.boundWait(req, r, err)
	}
	if errors.Is(err, ErrAwaitingStatement) {
		// Not concluded: neither failed nor neutral, which would satisfy a
		// required check. In progress until the statement arrives or the
		// wait ends.
		log.Info("waiting for a source proof", "why", err.Error(), "since", r.AwaitingSince)
		if hc, ok := e.Checks.(ports.HeldCheck); ok {
			// One check across the commit's runs: its id is recorded on
			// this run, for the next one to say on and conclude.
			r.ProveCheck = held
			e.report(ctx, func() error {
				id, err := hc.WaitOn(ctx, ports.NameProve, req.SHA, held, "Waiting for a source proof", verdict.Reason+
					"\n\nNo gate runs on this box: it builds from the commit's delivered statement, and asks for it "+
					"again at the next tick, until "+e.waitEnds(r)+".")
				if id != "" {
					r.ProveCheck = id
				}
				return err
			}, log, ports.NameProve)
		}
		return verdict, err
	}
	if err == nil {
		r.Skipped = true
		r.ProofNote = verdict.ProvenNote
	}
	conclusion, title, summary := ports.ProveSummary(r.Skipped, verdict.Reason, err)
	e.report(ctx, func() error {
		hc, ok := e.Checks.(ports.HeldCheck)
		if !ok {
			return e.complete(ctx, ports.NameProve, req.SHA, conclusion, title, summary)
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), completeTimeout)
		defer cancel()
		return hc.ConcludeOn(ctx, ports.NameProve, req.SHA, held, conclusion, title, summary)
	}, log, ports.NameProve)
	return verdict, err
}

// heldProveCheck is the prove check the commit's runs on the ref keep in
// progress while it waits for its statement: the newest run that waited
// holds it, unless a later run judged the commit (a verdict opens its own).
// A run that failed before judging anything, the box's failure, passes it
// on.
func (e *Engine) heldProveCheck(req Request) (string, error) {
	if e.Store == nil {
		return "", nil
	}
	runs, err := e.Store.List()
	if err != nil {
		return "", err
	}
	var mine []*run.Run
	for _, r := range runs {
		if r != nil && r.SHA == req.SHA && r.Ref == req.Ref && r.Phase.Terminal() {
			mine = append(mine, r)
		}
	}
	sort.SliceStable(mine, func(a, b int) bool { return finishedAt(mine[a]).After(finishedAt(mine[b])) })
	for _, r := range mine {
		switch {
		case r.Cause == run.CauseAwaitingStatement:
			return r.ProveCheck, nil
		case r.StatementNote != "", r.Phase == run.PhaseSucceeded:
			return "", nil
		}
	}
	return "", nil
}

func finishedAt(r *run.Run) time.Time {
	if r.FinishedAt.IsZero() {
		return r.StartedAt
	}
	return r.FinishedAt
}

// statementVerdict judges the commit's statement: the result, carrying the
// note it rests on, or why it doesn't stand.
func (e *Engine) statementVerdict(ctx context.Context, req Request, r *run.Run, policy isolation.Policy) (ports.ProvenanceResult, error) {
	refused := func(why string) (ports.ProvenanceResult, error) {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: why}, fmt.Errorf("%w: %s", ErrStatementRefused, why)
	}
	awaiting := func(why string) (ports.ProvenanceResult, error) {
		return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: why}, fmt.Errorf("%w: %s", ErrAwaitingStatement, why)
	}
	switch {
	case !policy.Skip:
		return ports.ProvenanceResult{Decision: ports.DecisionForbidden, Reason: ErrForkStatement.Error()}, ErrForkStatement
	case e.Statements == nil:
		return ports.ProvenanceResult{}, errors.New("this box has no statement checker: it builds nothing from statements")
	}
	if why := e.Statements.Refuses(); why != "" {
		return ports.ProvenanceResult{}, errors.New("this box judges no statement: " + why)
	}
	note, where, err := e.statementNote(ctx, req)
	switch {
	case err != nil:
		return ports.ProvenanceResult{}, err
	case note == "":
		return awaiting(fmt.Sprintf("no statement for %s in refs/notes/warden on %s", run.ShortSHA(req.SHA), where))
	}
	r.StatementNote, r.StatementBasis = note, e.StatementBasis(req.Pipeline)
	v := e.Statements.StatementFor(req.Pipeline.Prove.Require).VerifyNote(ctx, req.Dir, req.SHA, note, policy)
	switch v.Decision {
	case ports.DecisionSkipped:
	case ports.DecisionUnjudged:
		// The box's fault: the environment's backoff, never a refusal
		// that waits for a new note. Nothing was judged, so no note is
		// recorded: the wait goes on from where it started.
		r.StatementNote, r.StatementBasis = "", ""
		return v, errors.New("the box could not judge the statement: " + v.Reason)
	case ports.DecisionNotYet:
		r.StatementRetryAt = v.RetryAt.UTC().Format(time.RFC3339)
		return refused(v.Reason)
	default:
		return refused(v.Reason)
	}
	v.ProvenNote = note
	return v, nil
}

// statementNote is the commit's statement: the object id of the remote's
// note for it, which a read fetches into the box, and where it was read.
// The remote is where a statement is delivered, so the box's own copy never
// stands in for it: a note the box once took in would otherwise stand for
// the commit after the remote's changed. Without a remote, a local
// checkout, the box's own note.
func (e *Engine) statementNote(ctx context.Context, req Request) (string, string, error) {
	if e.Notes == nil || e.Republisher == nil {
		return "", "", errors.New("kiln cannot read notes: no note reader is configured")
	}
	remote := remoteOf(req)
	note, err := e.Republisher.RemoteNote(ctx, req.Dir, remote, req.SHA)
	if err == nil {
		return note, remote, nil
	}
	if _, perr := e.Notes.Published(ctx, req.Dir, remote, req.SHA); !errors.Is(perr, ports.ErrNoRemote) {
		return "", remote, fmt.Errorf("read the statement on %s: %w", remote, err)
	}
	note, err = e.Republisher.LocalNote(ctx, req.Dir, req.SHA)
	if err != nil {
		return "", "the box", fmt.Errorf("read the box's statement: %w", err)
	}
	return note, "the box", nil
}

// StatementMoved says whether a commit waiting for its statement, or red
// for one, has something new to judge: its wait has ended, or the remote's
// note for it is not the object its last run judged. One read of the
// remote's note; no signature is checked and nothing is recorded.
func (e *Engine) StatementMoved(ctx context.Context, req Request) (bool, error) {
	last := e.lastStatementRun(req)
	if last == nil {
		return true, nil
	}
	if last.Cause == run.CauseAwaitingStatement && e.waitOver(last) {
		return true, nil
	}
	if at, err := time.Parse(time.RFC3339, last.StatementRetryAt); err == nil && !e.now().Before(at) {
		return true, nil
	}
	// A refusal rests on the note and on what judged it. Without a note,
	// what judges is never asked, so only a note can change the answer.
	// What judged is the plan that governs the run, as Execute takes it:
	// the commit's own for a release or a trusted push to the watched
	// branch, never the copy this process loaded at its start.
	if last.StatementNote != "" {
		governing, _, err := e.pipelineFor(ctx, req, ports.DiscardLogger())
		if err != nil {
			return false, err
		}
		if last.StatementBasis != e.StatementBasis(governing) {
			return true, nil
		}
	}
	note, _, err := e.statementNote(ctx, req)
	if err != nil {
		return false, err
	}
	return note != last.StatementNote, nil
}

// StatementBasis fingerprints what a judgment of a statement under p rests
// on: the run's inputs (kiln, its tools, the plan with its require) and the
// box's keys, retired keys and minimum. A hash, never a key.
func (e *Engine) StatementBasis(p config.Pipeline) string {
	box := ""
	if e.Statements != nil {
		box = e.Statements.Fingerprint()
	}
	sum := sha256.Sum256([]byte(e.Inputs(p) + "\n" + box))
	return hex.EncodeToString(sum[:8])
}

// lastStatementRun is the latest finished failed run of the commit on the
// ref, when it waited for or was refused its statement.
func (e *Engine) lastStatementRun(req Request) *run.Run {
	if e.Store == nil {
		return nil
	}
	_, _, latest := failureHistory(e.Store, req.SHA, req.Ref)
	if latest == nil || (latest.Cause != run.CauseAwaitingStatement && latest.Cause != run.CauseStatement) {
		return nil
	}
	return latest
}

// waitOver says whether r's wait for its statement has passed the bound.
func (e *Engine) waitOver(r *run.Run) bool {
	since, err := time.Parse(time.RFC3339, r.AwaitingSince)
	return err != nil || e.now().Sub(since) > e.statementWait()
}

func (e *Engine) statementWait() time.Duration {
	if e.StatementWait <= 0 {
		return DefaultStatementWait
	}
	return e.StatementWait
}

// boundWait records since when the commit waits, carried on from its last
// waiting run, and ends the wait once the box's bound has passed.
func (e *Engine) boundWait(req Request, r *run.Run, awaiting error) error {
	now := e.now()
	since := now
	t, ok, err := e.waitStart(req)
	if err != nil {
		// What the commit waited for so far can't be told: the box's
		// failure, never a wait started over.
		return fmt.Errorf("read the commit's wait from the run ledger: %w", err)
	}
	if ok {
		since = t
	}
	r.AwaitingSince = since.UTC().Format(time.RFC3339)
	wait := e.statementWait()
	if now.Sub(since) > wait {
		return fmt.Errorf("%w within %s of the first attempt (%s): %s",
			ErrNoStatementArrived, wait, r.AwaitingSince, strings.TrimPrefix(awaiting.Error(), ErrAwaitingStatement.Error()+": "))
	}
	return awaiting
}

// waitStart is when the commit's current wait for its statement began:
// the newest finished run of it on the ref decides. One that waited
// carries it on, a run that timed out its wait included, so a retry or a
// later tick never starts the bound over. One that judged a note, refused
// or passed, ends the wait: one after it starts afresh. A run that never
// got as far (a note it could not read, the box's own failure) neither
// carries nor ends it.
func (e *Engine) waitStart(req Request) (time.Time, bool, error) {
	if e.Store == nil {
		return time.Time{}, false, nil
	}
	runs, err := e.Store.List()
	if err != nil {
		return time.Time{}, false, err
	}
	var mine []*run.Run
	for _, r := range runs {
		if r != nil && r.SHA == req.SHA && r.Ref == req.Ref && r.Phase.Terminal() {
			mine = append(mine, r)
		}
	}
	when := func(r *run.Run) time.Time {
		if r.FinishedAt.IsZero() {
			return r.StartedAt
		}
		return r.FinishedAt
	}
	sort.SliceStable(mine, func(a, b int) bool { return when(mine[a]).After(when(mine[b])) })
	for _, r := range mine {
		switch {
		case r.AwaitingSince != "":
			t, err := time.Parse(time.RFC3339, r.AwaitingSince)
			if err != nil {
				return time.Time{}, false, fmt.Errorf("run %s's wait start %q: %w", r.ID, r.AwaitingSince, err)
			}
			return t, true, nil
		case r.StatementNote != "", r.Phase == run.PhaseSucceeded:
			return time.Time{}, false, nil
		}
	}
	return time.Time{}, false, nil
}

// waitEnds is when the commit's wait for its statement ends.
func (e *Engine) waitEnds(r *run.Run) string {
	since, err := time.Parse(time.RFC3339, r.AwaitingSince)
	if err != nil {
		return "the box's wait ends"
	}
	return since.Add(e.statementWait()).UTC().Format(time.RFC3339)
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}
