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

// A wait that ran out stays run out: a retry with still no statement fails
// at once, and the check is not pending again.
func TestARetryAfterTheWaitRanOutDoesNotWaitAgain(t *testing.T) {
	h, _, r := statementBox(t, &remoteNotes{}, true)
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h.engine.Now = func() time.Time { return now }
	h.engine.StatementWait = 24 * time.Hour
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("first attempt: %v", err)
	}
	now = start.Add(25 * time.Hour)
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrNoStatementArrived) {
		t.Fatalf("after the wait: %v", err)
	}
	now = start.Add(26 * time.Hour)
	retry := r
	retry.Retry = &run.RetryRequest{ID: "r1", Reason: "try again"}
	got, err := h.engine.Execute(t.Context(), retry)
	if !errors.Is(err, ErrNoStatementArrived) || got.Cause != run.CauseStatement {
		t.Fatalf("a retry with no statement: err = %v, cause = %q, want it failed at once", err, got.Cause)
	}
	if w := h.checks.WaitingTitle(ports.NameProve); w != "" {
		t.Errorf("the check waits again: %q", w)
	}
	if got.AwaitingSince != start.Format(time.RFC3339) {
		t.Errorf("waiting since %q, want the first attempt's %s", got.AwaitingSince, start.Format(time.RFC3339))
	}
}

// A note that could not be read between two waiting attempts does not
// start the wait over: the bound counts from the first attempt.
func TestAFailedReadBetweenWaitsKeepsTheWaitsStart(t *testing.T) {
	n := &remoteNotes{}
	h, _, r := statementBox(t, n, true)
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h.engine.Now = func() time.Time { return now }
	h.engine.StatementWait = 24 * time.Hour
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("first attempt: %v", err)
	}
	now = start.Add(23 * time.Hour)
	n.err = errors.New("ls-remote: could not read from remote repository")
	if _, err := h.engine.Execute(t.Context(), r); err == nil || errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("a failed read: %v, want the read's failure", err)
	}
	n.err = nil
	now = start.Add(25 * time.Hour)
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrNoStatementArrived) {
		t.Fatalf("25 hours after the first attempt: %v, want the wait over", err)
	}
}

// statementPlan is a statement plan for every event, requiring require.
func statementPlan(t *testing.T, require string) config.Pipeline {
	t.Helper()
	p, err := config.Parse(strings.NewReader(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove]
  tag: [prove]
prove:
  from: statement
  require: [` + require + `]
`))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A run governed by its commit's plan is judged again only when something
// it rested on changed: the plan compared is the one that governed it, not
// the box checkout's.
func TestARefusalUnderTheCommitsPlanIsNotJudgedAgainEveryTick(t *testing.T) {
	for name, c := range map[string]struct {
		event isolation.Event
		ref   string
	}{
		"a tag":                        {isolation.EventTag, tagRef},
		"a push to the watched branch": {isolation.EventPush, "refs/heads/main"},
	} {
		t.Run(name, func(t *testing.T) {
			h, box, commit, _ := watchedRefHarness(t)
			withNotes(h, &remoteNotes{published: true, gates: 1})
			h.engine.Statements = &statementChecks{verdict: ports.ProvenanceResult{
				Decision: ports.DecisionReprove, Reason: "statement refused: required-step"}}
			box.pipeline, commit.pipeline = statementPlan(t, "lint, test"), statementPlan(t, "lint")
			r := req(t, c.event, false, c.ref)
			r.Pipeline = box.pipeline
			if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrStatementRefused) {
				t.Fatalf("err = %v, want the statement refused", err)
			}
			moved, err := h.engine.StatementMoved(t.Context(), r)
			if err != nil || moved {
				t.Errorf("nothing changed: moved = %v, err = %v; want it left alone", moved, err)
			}
			// The commit's own plan changing is something new.
			commit.pipeline = statementPlan(t, "test")
			if moved, _ := h.engine.StatementMoved(t.Context(), r); !moved {
				t.Error("the governing plan changed and nothing judges it again")
			}
		})
	}
}

// A plan built from statements opens no prove check of its own: waiting
// says so on the commit's open check, and the verdict concludes it, so no
// waiting attempt leaves a check behind (#413 review).
func TestAStatementRunOpensNoCheckOfItsOwn(t *testing.T) {
	n := &remoteNotes{}
	h, _, r := statementBox(t, n, true)
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatal(err)
	}
	n.published, n.gates = true, 1
	if _, err := h.engine.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	for _, e := range h.checks.Events {
		if e.Name == ports.NameProve && e.Started {
			t.Errorf("a prove check was opened: %+v", e)
		}
	}
}

// A run that passed on a note ends a wait as a refusal does: a commit that
// waits again after it counts from its new first attempt. The newest run
// decides.
func TestARunThatPassedEndsTheWait(t *testing.T) {
	n := &remoteNotes{}
	h, _, r := statementBox(t, n, true)
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h.engine.Now = func() time.Time { return now }
	h.engine.StatementWait = 24 * time.Hour
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("first attempt: %v", err)
	}
	now = start.Add(time.Hour)
	n.published, n.gates = true, 1
	if _, err := h.engine.Execute(t.Context(), r); err != nil {
		t.Fatalf("with its statement: %v", err)
	}
	// The note is gone again; a retry two days on waits anew.
	n.published, n.gates = false, 0
	now = start.Add(48 * time.Hour)
	retry := r
	retry.Retry = &run.RetryRequest{ID: "r2", Reason: "again"}
	got, err := h.engine.Execute(t.Context(), retry)
	if !errors.Is(err, ErrAwaitingStatement) || got.AwaitingSince != now.Format(time.RFC3339) {
		t.Errorf("err = %v, waiting since %q; want a new wait from %s", err, got.AwaitingSince, now.Format(time.RFC3339))
	}
}

// flakyLedger is a ledger whose runs can't be listed while fail is set.
type flakyLedger struct {
	ports.Ledger
	fail *bool
}

func (l flakyLedger) List() ([]*run.Run, error) {
	if *l.fail {
		return nil, errors.New("state.json: unexpected end of JSON input")
	}
	return l.Ledger.List()
}

// A ledger that can't be read tells nothing about a wait: the run fails as
// the box's, and the wait's start is kept for the next one.
func TestAnUnreadableLedgerDoesNotStartTheWaitOver(t *testing.T) {
	h, _, r := statementBox(t, &remoteNotes{}, true)
	fail := false
	h.engine.Store = flakyLedger{Ledger: h.engine.Store, fail: &fail}
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h.engine.Now = func() time.Time { return now }
	h.engine.StatementWait = 24 * time.Hour
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("first attempt: %v", err)
	}
	now, fail = start.Add(25*time.Hour), true
	if _, err := h.engine.Execute(t.Context(), r); err == nil || errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("with the ledger unreadable: %v, want the box's failure", err)
	}
	now, fail = start.Add(26*time.Hour), false
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrNoStatementArrived) {
		t.Fatalf("after: %v, want the wait over, counted from the first attempt", err)
	}
}

// A wait's start the ledger holds but that can't be read is the box's
// failure, never a wait started over.
func TestAnUnreadableWaitStartDoesNotStartTheWaitOver(t *testing.T) {
	h, _, r := statementBox(t, &remoteNotes{}, true)
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h.engine.Now = func() time.Time { return now }
	h.engine.StatementWait = 24 * time.Hour
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("first attempt: %v", err)
	}
	runs, err := h.store.List()
	if err != nil || len(runs) != 1 {
		t.Fatalf("%d runs, err %v", len(runs), err)
	}
	runs[0].AwaitingSince = "not a time"
	if err := h.store.Save(runs[0]); err != nil {
		t.Fatal(err)
	}
	now = start.Add(time.Hour)
	if _, err := h.engine.Execute(t.Context(), r); err == nil || errors.Is(err, ErrAwaitingStatement) {
		t.Errorf("an unreadable start: %v, want the box's failure", err)
	}
}

// The commit keeps one prove check across its runs: the first wait's
// check is recorded on the run, the next wait says what it waits for on
// it, and the verdict concludes it.
func TestAWaitingCommitKeepsOneProveCheck(t *testing.T) {
	n := &remoteNotes{}
	h, _, r := statementBox(t, n, true)
	first, err := h.engine.Execute(t.Context(), r)
	if !errors.Is(err, ErrAwaitingStatement) || first.ProveCheck == "" {
		t.Fatalf("first wait: %v, held %q", err, first.ProveCheck)
	}
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("second wait: %v", err)
	}
	n.published, n.gates = true, 1
	if _, err := h.engine.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, e := range h.checks.Events {
		if e.Name == ports.NameProve && !e.Started {
			said = append(said, e.Held)
		}
	}
	if len(said) != 3 || said[0] != "" || said[1] != first.ProveCheck || said[2] != first.ProveCheck {
		t.Errorf("said on %q, want a new check, then %q twice", said, first.ProveCheck)
	}
}

// A run that read a note but could not judge it ends no wait: only a
// refusal or a pass does.
func TestAnUndecidedNoteEndsNoWait(t *testing.T) {
	n := &remoteNotes{}
	h, checks, r := statementBox(t, n, true)
	start := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	h.engine.Now = func() time.Time { return now }
	h.engine.StatementWait = 24 * time.Hour
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("first attempt: %v", err)
	}
	now = start.Add(time.Hour)
	n.published, n.gates = true, 1
	checks.verdict = ports.ProvenanceResult{Decision: ports.DecisionUnjudged, Reason: "the box could not read the note"}
	if _, err := h.engine.Execute(t.Context(), r); err == nil || errors.Is(err, ErrAwaitingStatement) {
		t.Fatalf("an undecided note: %v, want the box's failure", err)
	}
	n.published, n.gates = false, 0
	now = start.Add(25 * time.Hour)
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrNoStatementArrived) {
		t.Errorf("25 hours after the first attempt: %v, want the wait over", err)
	}
}

// A ledger that can't be read tells nothing about the check a commit
// holds: the run fails as the box's, and no other check is opened.
func TestAnUnreadableLedgerOpensNoOtherCheck(t *testing.T) {
	n := &remoteNotes{}
	h, _, r := statementBox(t, n, true)
	if _, err := h.engine.Execute(t.Context(), r); !errors.Is(err, ErrAwaitingStatement) {
		t.Fatal(err)
	}
	before := len(h.checks.Events)
	fail := true
	h.engine.Store = flakyLedger{Ledger: h.engine.Store, fail: &fail}
	n.published, n.gates = true, 1
	if _, err := h.engine.Execute(t.Context(), r); err == nil {
		t.Fatal("ran with the ledger unreadable")
	}
	for _, e := range h.checks.Events[before:] {
		if e.Name == ports.NameProve {
			t.Errorf("a prove check was said on with the ledger unreadable: %+v", e)
		}
	}
}

// A run that failed before it judged anything, the box's failure, does
// not drop the check the commit holds: the next run still says on it.
func TestABoxFailureInBetweenKeepsTheHeldCheck(t *testing.T) {
	n := &remoteNotes{}
	h, _, r := statementBox(t, n, true)
	first, err := h.engine.Execute(t.Context(), r)
	if !errors.Is(err, ErrAwaitingStatement) || first.ProveCheck == "" {
		t.Fatalf("first wait: %v, held %q", err, first.ProveCheck)
	}
	store := h.engine.Store
	fail := true
	h.engine.Store = flakyLedger{Ledger: store, fail: &fail}
	if _, err := h.engine.Execute(t.Context(), r); err == nil {
		t.Fatal("ran with the ledger unreadable")
	}
	h.engine.Store = store
	n.published, n.gates = true, 1
	if _, err := h.engine.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	last := h.checks.Events[len(h.checks.Events)-1]
	if last.Name != ports.NameProve || last.Held != first.ProveCheck {
		t.Errorf("verdict said on %q, want the held %q", last.Held, first.ProveCheck)
	}
}
