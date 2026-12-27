package engine

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// statementChecks answers every note with verdict, recording what the plan
// required and which note it was asked about.
type statementChecks struct {
	refuses     string
	fingerprint string
	verdict     ports.ProvenanceResult
	required    []string
	asked       []string
}

func (s *statementChecks) Refuses() string { return s.refuses }

func (s *statementChecks) Fingerprint() string { return s.fingerprint }

func (s *statementChecks) StatementFor(require []string) ports.NoteVerifier {
	s.required = require
	return noteVerifierFunc(func(note string) ports.ProvenanceResult {
		s.asked = append(s.asked, note)
		return s.verdict
	})
}

const statementYAML = `
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove]
prove:
  from: statement
  require: [lint, test]
`

// statementBox is a box whose plan builds from a delivered statement, whose
// note for the commit is n's, with every prover call counted.
func statementBox(t *testing.T, n *remoteNotes, accepted bool) (*harness, *statementChecks, Request) {
	t.Helper()
	h := withNotes(newHarness(t), n)
	checks := &statementChecks{verdict: ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "statement refused: required-step"}}
	if accepted {
		checks.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "statement passes"}
	}
	h.engine.Statements = checks
	p, err := config.Parse(strings.NewReader(statementYAML))
	if err != nil {
		t.Fatal(err)
	}
	r := req(t, isolation.EventPush, false, "refs/heads/main")
	r.Pipeline = p
	return h, checks, r
}

// ADR 0022 step 2: a commit whose own statement passes builds, and no gate
// runs on the box.
func TestACommitWithAPassingStatementBuildsWithoutAGate(t *testing.T) {
	h, checks, r := statementBox(t, &remoteNotes{published: true, gates: 1}, true)
	got, err := h.engine.Execute(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if h.proved != 0 || !got.Skipped || got.ProofNote != "note-of-gate-1" {
		t.Errorf("proved = %d, skipped = %v, note = %q", h.proved, got.Skipped, got.ProofNote)
	}
	if strings.Join(checks.required, ",") != "lint,test" || len(checks.asked) != 1 {
		t.Errorf("required %q, asked about %q", checks.required, checks.asked)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionSuccess {
		t.Errorf("check = %s, want success", c)
	}
}

// No statement yet: the commit waits for one. Not a red failure: the run
// is recorded as waiting and its check stays in progress.
func TestACommitWithNoStatementYetWaitsForOne(t *testing.T) {
	for name, n := range map[string]*remoteNotes{
		"none on the box":           {published: false, gates: 0},
		"on the box, not on remote": {published: false, gates: 1},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, r := statementBox(t, n, true)
			got, err := h.engine.Execute(t.Context(), r)
			if !errors.Is(err, ErrAwaitingStatement) {
				t.Fatalf("err = %v, want ErrAwaitingStatement", err)
			}
			if got.Cause != run.CauseAwaitingStatement || h.proved != 0 {
				t.Errorf("cause = %q, proved = %d", got.Cause, h.proved)
			}
			if w := h.checks.WaitingTitle(ports.NameProve); w != "Waiting for a source proof" {
				t.Errorf("the check says %q, want it waiting for a source proof", w)
			}
			if c, done := h.checks.Conclusions(ports.NameProve); done {
				t.Errorf("check completed as %s while waiting for a statement", c)
			}
			if !strings.Contains(err.Error(), "refs/notes/warden") {
				t.Errorf("err %q does not say where it looked", err)
			}
		})
	}
}

// A statement that is there and refused fails at once, as the commit's
// failure, with the checker's reason; still no gate.
func TestARefusedStatementFailsTheCommit(t *testing.T) {
	h, _, r := statementBox(t, &remoteNotes{published: true, gates: 1}, false)
	got, err := h.engine.Execute(t.Context(), r)
	if err == nil || got.Cause != run.CauseStatement || h.proved != 0 {
		t.Fatalf("err = %v, cause = %q, proved = %d", err, got.Cause, h.proved)
	}
	if got.StatementNote != "note-of-gate-1" {
		t.Errorf("the run does not record the note it refused: %q", got.StatementNote)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionFailure {
		t.Errorf("check = %s, want failure", c)
	}
	if !strings.Contains(h.checks.Summary(ports.NameProve), "required-step") {
		t.Errorf("summary %q does not give the reason", h.checks.Summary(ports.NameProve))
	}
}

// A fork's pull request is never built from a statement: refused, with no
// note read and no gate.
func TestAForksPullRequestIsNeverBuiltFromAStatement(t *testing.T) {
	h, checks, r := statementBox(t, &remoteNotes{published: true, gates: 1}, true)
	r.Event, r.Fork, r.Ref = isolation.EventPullRequest, true, "refs/pull/7/head"
	got, err := h.engine.Execute(t.Context(), r)
	if err == nil || got.Cause != run.CauseCommit || h.proved != 0 || len(checks.asked) != 0 {
		t.Fatalf("err = %v, cause = %q, proved = %d, asked = %q", err, got.Cause, h.proved, checks.asked)
	}
	if !strings.Contains(err.Error(), "fork") {
		t.Errorf("err %q does not say why", err)
	}
}

// Waiting is bounded: once KILN_STATEMENT_WAIT has passed since the first
// attempt, the commit fails as having no source proof, and settles.
func TestAStatementThatNeverArrivesFailsAfterTheWait(t *testing.T) {
	h, _, r := statementBox(t, &remoteNotes{}, true)
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h.engine.Now = func() time.Time { return now }
	h.engine.StatementWait = 24 * time.Hour
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("first attempt: %v", err)
	}
	now = start.Add(25 * time.Hour)
	got, err := h.engine.Execute(t.Context(), r)
	if !errors.Is(err, ErrNoStatementArrived) || got.Cause != run.CauseStatement {
		t.Fatalf("after the wait: err = %v, cause = %q", err, got.Cause)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionFailure {
		t.Errorf("check = %s, want failure", c)
	}
}

// A waiting commit is looked at again at every tick: no backoff, and it
// never counts towards the box's own retry limits.
func TestAWaitingCommitIsAskedAgainAtTheNextTick(t *testing.T) {
	h, _, r := statementBox(t, &remoteNotes{}, true)
	for range EnvironmentRetryLimit + 1 {
		if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
			t.Fatal(err)
		}
	}
	if v, wait := Decide(h.store, r.SHA, r.Ref, time.Now(), h.engine.Inputs(r.Pipeline)); v != AwaitStatement || wait != 0 {
		t.Errorf("Decide = %v after %v, want AwaitStatement at once", v, wait)
	}
}

// A box that judges no statement (no pinned key, no minimum steps) fails
// the run as its own fault, not the commit's, and reads no note.
func TestABoxWithoutAMinimumBuildsNothingFromStatements(t *testing.T) {
	h, checks, r := statementBox(t, &remoteNotes{published: true, gates: 1}, true)
	checks.refuses = "KILN_STATEMENT_REQUIRE is empty"
	got, err := h.engine.Execute(t.Context(), r)
	if err == nil || got.Cause != run.CauseEnvironment || h.proved != 0 || len(checks.asked) != 0 {
		t.Fatalf("err = %v, cause = %q, proved = %d, asked = %q", err, got.Cause, h.proved, checks.asked)
	}
	if !strings.Contains(err.Error(), "KILN_STATEMENT_REQUIRE") {
		t.Errorf("err %q does not say why", err)
	}
}

// A slotless start judges a note with warden's verifier: never for a plan
// built from statements, whose run takes its slot.
func TestAStatementPlanTakesNoSlotlessStart(t *testing.T) {
	h, checks, r := statementBox(t, &remoteNotes{published: true, gates: 1}, true)
	r.Event, r.Ref, r.Slotless = isolation.EventPullRequest, "refs/pull/7/head", true
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrNeedsSlot) {
		t.Fatalf("err = %v, want ErrNeedsSlot", err)
	}
	if len(checks.asked) != 0 || h.proved != 0 {
		t.Errorf("asked = %q, proved = %d", checks.asked, h.proved)
	}
}

// The statement is the remote's note for the commit, not the box's copy: a
// note the box once took in can't keep standing for the commit (#402
// review).
func TestTheStatementJudgedIsTheRemotes(t *testing.T) {
	h, checks, r := statementBox(t, &remoteNotes{published: true, gates: 1, remoteNote: "note-on-the-remote"}, true)
	got, err := h.engine.Execute(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(checks.asked, ",") != "note-on-the-remote" || got.ProofNote != "note-on-the-remote" {
		t.Errorf("asked about %q, built on %q", checks.asked, got.ProofNote)
	}
}

// Without a remote (a local checkout), the box's own note is the statement.
func TestWithoutARemoteTheBoxsNoteIsTheStatement(t *testing.T) {
	h, checks, r := statementBox(t, &remoteNotes{gates: 1, err: ports.ErrNoRemote}, true)
	if _, err := h.engine.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if strings.Join(checks.asked, ",") != "note-of-gate-1" {
		t.Errorf("asked about %q", checks.asked)
	}
}

// A refused statement is judged again as soon as the remote's note for the
// commit is another object: a good note pushed over a bad one turns the
// commit green at the next tick. While it is the same object, a tick does
// nothing: no run, no check, no signature check.
func TestARefusedStatementIsJudgedAgainOnlyWhenItsNoteChanges(t *testing.T) {
	n := &remoteNotes{published: true, gates: 1}
	h, checks, r := statementBox(t, n, false)
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrStatementRefused) {
		t.Fatal(err)
	}
	if v, _ := Decide(h.store, r.SHA, r.Ref, time.Now(), h.engine.Inputs(r.Pipeline)); v != AwaitStatement {
		t.Fatalf("Decide = %v, want AwaitStatement", v)
	}
	for range 3 {
		if moved, err := h.engine.StatementMoved(t.Context(), r); err != nil || moved {
			t.Fatalf("the same note: moved = %v, err = %v", moved, err)
		}
	}
	if len(checks.asked) != 1 {
		t.Errorf("an unchanged note was checked again: %q", checks.asked)
	}

	n.gates = 2
	checks.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "statement passes"}
	if moved, err := h.engine.StatementMoved(t.Context(), r); err != nil || !moved {
		t.Fatalf("a new note: moved = %v, err = %v", moved, err)
	}
	got, err := h.engine.Execute(t.Context(), r)
	if err != nil || got.ProofNote != "note-of-gate-2" {
		t.Fatalf("err = %v, built on %q", err, got.ProofNote)
	}
}

// A green commit is never judged again: a bad note pushed afterwards
// changes nothing.
func TestABadNoteAfterTheBuildChangesNothing(t *testing.T) {
	n := &remoteNotes{published: true, gates: 1}
	h, _, r := statementBox(t, n, true)
	if _, err := h.engine.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	n.gates = 2
	if v, _ := Decide(h.store, r.SHA, r.Ref, time.Now(), h.engine.Inputs(r.Pipeline)); v != Built {
		t.Errorf("Decide = %v, want Built", v)
	}
}

// A fork's pull request, refused for good, is not looked at every tick.
func TestARefusedForkIsNotLookedAtAgain(t *testing.T) {
	h, _, r := statementBox(t, &remoteNotes{published: true, gates: 1}, true)
	r.Event, r.Fork, r.Ref = isolation.EventPullRequest, true, "refs/pull/7/head"
	if _, err := h.engine.Execute(t.Context(), r); err == nil {
		t.Fatal("a fork built from a statement")
	}
	if v, _ := Decide(h.store, r.SHA, r.Ref, time.Now(), h.engine.Inputs(r.Pipeline)); v == AwaitStatement {
		t.Error("a fork's refusal is looked at again every tick")
	}
}

// Waiting records one run when the wait starts, none while nothing
// changes, and ends at the box's bound. A statement that arrives after the
// wait ended is built at the next tick, by the box.
func TestAStatementAfterTheWaitEndedIsBuiltAtTheNextTick(t *testing.T) {
	n := &remoteNotes{published: true}
	h, _, r := statementBox(t, n, true)
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h.engine.Now = func() time.Time { return now }
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatal(err)
	}
	now = start.Add(time.Hour)
	if moved, err := h.engine.StatementMoved(t.Context(), r); err != nil || moved {
		t.Fatalf("an hour in, nothing new: moved = %v, err = %v", moved, err)
	}
	now = start.Add(25 * time.Hour)
	if moved, _ := h.engine.StatementMoved(t.Context(), r); !moved {
		t.Fatal("the wait ended and nothing ends it")
	}
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrNoStatementArrived) {
		t.Fatal(err)
	}
	if moved, _ := h.engine.StatementMoved(t.Context(), r); moved {
		t.Fatal("still no statement, yet it would run again")
	}

	n.gates = 1
	if moved, _ := h.engine.StatementMoved(t.Context(), r); !moved {
		t.Fatal("a late statement is not seen")
	}
	if _, err := h.engine.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	runs, _ := h.store.List()
	if len(runs) != 3 {
		t.Errorf("%d runs recorded, want 3: the wait's start, its end, the build", len(runs))
	}
}

// refusedOnce is a box whose commit's statement was refused, with the box's
// keys fingerprinted as fp.
func refusedOnce(t *testing.T) (*harness, *statementChecks, Request) {
	t.Helper()
	h, checks, r := statementBox(t, &remoteNotes{published: true, gates: 1}, false)
	checks.fingerprint = "keys-1"
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrStatementRefused) {
		t.Fatal(err)
	}
	return h, checks, r
}

// A refusal rests on the note and on what the box judged it with: its keys,
// retired keys and minimum, and the run's inputs. Either changing means
// judge again; neither changing means nothing runs (#402 review, a and b).
func TestARefusedStatementIsJudgedAgainWhenWhatItRestedOnChanges(t *testing.T) {
	t.Run("nothing changed", func(t *testing.T) {
		h, checks, r := refusedOnce(t)
		if moved, err := h.engine.StatementMoved(t.Context(), r); err != nil || moved {
			t.Errorf("moved = %v, err = %v", moved, err)
		}
		if len(checks.asked) != 1 {
			t.Errorf("checked again: %q", checks.asked)
		}
	})
	t.Run("the operator repaired the keys", func(t *testing.T) {
		h, checks, r := refusedOnce(t)
		checks.fingerprint = "keys-2"
		if moved, _ := h.engine.StatementMoved(t.Context(), r); !moved {
			t.Error("new keys, and the refusal stands")
		}
	})
	t.Run("a new kiln", func(t *testing.T) {
		h, _, r := refusedOnce(t)
		h.engine.KilnVersion = "v9.9.9"
		if moved, _ := h.engine.StatementMoved(t.Context(), r); !moved {
			t.Error("a new kiln, and the refusal stands")
		}
	})
	t.Run("the plan requires other steps", func(t *testing.T) {
		h, _, r := refusedOnce(t)
		p, err := config.Parse(strings.NewReader(strings.Replace(statementYAML, "[lint, test]", "[lint]", 1)))
		if err != nil {
			t.Fatal(err)
		}
		r.Pipeline = p
		if moved, _ := h.engine.StatementMoved(t.Context(), r); !moved {
			t.Error("another require, and the refusal stands")
		}
	})
}

// What the box could not judge fails the run as the box's own, on the
// usual backoff: never a refusal that waits for a new note (#402 review, c).
func TestAStatementTheBoxCouldNotJudgeIsTheBoxsFailure(t *testing.T) {
	h, checks, r := statementBox(t, &remoteNotes{published: true, gates: 1}, false)
	checks.verdict = ports.ProvenanceResult{Decision: ports.DecisionUnjudged, Reason: "note abc is not a blob the box holds"}
	got, err := h.engine.Execute(t.Context(), r)
	if err == nil || errors.Is(err, ErrStatementRefused) || got.Cause != run.CauseEnvironment {
		t.Fatalf("err = %v, cause = %q", err, got.Cause)
	}
	if v, _ := Decide(h.store, r.SHA, r.Ref, time.Now(), h.engine.Inputs(r.Pipeline)); v == AwaitStatement {
		t.Error("a box's fault waits for a new note")
	}
}

// A statement from the future is red for now and asked again by the time
// it gives, with the note unchanged (#402 review, d).
func TestAStatementFromTheFutureIsAskedAgainByItsTime(t *testing.T) {
	h, checks, r := statementBox(t, &remoteNotes{published: true, gates: 1}, false)
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h.engine.Now = func() time.Time { return now }
	// Its run ends in 3 hours: it counts from then, less the skew.
	countsFrom := start.Add(3*time.Hour - 5*time.Minute)
	checks.verdict = ports.ProvenanceResult{Decision: ports.DecisionNotYet,
		Reason: "statement refused: future, counts from " + countsFrom.Format(time.RFC3339), RetryAt: countsFrom}
	got, err := h.engine.Execute(t.Context(), r)
	if !errors.Is(err, ErrStatementRefused) || got.Cause != run.CauseStatement {
		t.Fatalf("err = %v, cause = %q", err, got.Cause)
	}
	if !strings.Contains(err.Error(), countsFrom.Format(time.RFC3339)) {
		t.Errorf("err %q does not say when it counts", err)
	}
	for _, at := range []time.Duration{10 * time.Minute, time.Hour, 3*time.Hour - 6*time.Minute} {
		now = start.Add(at)
		if moved, _ := h.engine.StatementMoved(t.Context(), r); moved {
			t.Errorf("asked again at +%s, before it can count", at)
		}
	}
	now = countsFrom
	if moved, _ := h.engine.StatementMoved(t.Context(), r); !moved {
		t.Error("not asked again when it can count")
	}
}

// With no note, the box's keys never judged anything: changing them does
// not restart a commit's wait or judge it again; only a note does.
func TestNoNoteMeansTheBoxsKeysChangeNothing(t *testing.T) {
	h, checks, r := statementBox(t, &remoteNotes{published: true}, true)
	checks.fingerprint = "keys-1"
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatal(err)
	}
	checks.fingerprint = "keys-2"
	if moved, err := h.engine.StatementMoved(t.Context(), r); err != nil || moved {
		t.Errorf("moved = %v, err = %v", moved, err)
	}
}
