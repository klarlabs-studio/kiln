package engine

import (
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// #412: a red pull request head rebuilt with no new commit, because the
// box's inputs changed or a backoff ran out, is a rerun that may wait for an
// idle machine. Nothing else is: a push, a head never built, a head that
// moved back, a proof that only failed to publish.
func TestOnlyAnAutomaticRerunOfARedPullRequestIsHeld(t *testing.T) {
	const pr = "refs/pull/7/head"
	failedAt := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		ref   string
		cause run.Cause
		none  bool
		want  bool
	}{
		"red on its own merits": {pr, run.CauseCommit, false, true},
		// Red through the box, not its own fault: the rerun is its way back
		// to green, already under the environment backoff.
		"red for the box's reasons":      {pr, run.CauseEnvironment, false, false},
		"red, from a kiln before causes": {pr, "", false, true},
		"never built":                    {pr, "", true, false},
		"a push to main":                 {"refs/heads/main", run.CauseCommit, false, false},
		"a tag":                          {"refs/tags/v1.0.0", run.CauseCommit, false, false},
		"a branch named like a pull":     {"refs/heads/refs/pull/7/head", run.CauseCommit, false, false},
		"its head moved back":            {pr, run.CauseSuperseded, false, false},
		"its proof only failed to post":  {pr, run.CauseProvenance, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := store.NewMemory()
			if !c.none {
				saveFailure(t, s, c.ref, c.cause, "inputs-a", failedAt)
			}
			if got := RedRerun(s, sha, c.ref); got != c.want {
				t.Errorf("RedRerun = %v, want %v", got, c.want)
			}
		})
	}
}

// A head that passed is built, not rerun.
func TestAGreenHeadIsNoRerun(t *testing.T) {
	const pr = "refs/pull/7/head"
	s := store.NewMemory()
	saveFailure(t, s, pr, run.CauseCommit, "inputs-a", time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	ok := run.New(sha, pr, "pull_request", false, "o/r")
	ok.Succeed()
	if err := s.Save(ok); err != nil {
		t.Fatal(err)
	}
	if RedRerun(s, sha, pr) {
		t.Error("a head that passed is held as a red rerun")
	}
}

// #414: a commit red on its own merits whose inputs changed since is a
// tools rerun, on any ref. Nothing else is.
func TestOnlyARedCommitWhoseInputsChangedIsAToolsRerun(t *testing.T) {
	failedAt := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		ref    string
		cause  run.Cause
		inputs string
		none   bool
		want   bool
	}{
		"main, red, tools changed":         {"refs/heads/main", run.CauseCommit, "inputs-a", false, true},
		"a pull request, tools changed":    {"refs/pull/7/head", run.CauseCommit, "inputs-a", false, true},
		"the same tools":                   {"refs/heads/main", run.CauseCommit, "inputs-now", false, false},
		"red for the box's reasons":        {"refs/heads/main", run.CauseEnvironment, "inputs-a", false, false},
		"no inputs recorded":               {"refs/heads/main", run.CauseCommit, "", false, false},
		"never built":                      {"refs/heads/main", run.CauseCommit, "", true, false},
		"its proof only failed to publish": {"refs/heads/main", run.CauseProvenance, "inputs-a", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := store.NewMemory()
			if !c.none {
				saveFailure(t, s, c.ref, c.cause, c.inputs, failedAt)
			}
			if got := ToolsRerun(s, sha, c.ref, "inputs-now"); got != c.want {
				t.Errorf("ToolsRerun = %v, want %v", got, c.want)
			}
		})
	}
}

// unreadable is a ledger that can't be listed.
type unreadable struct{ ports.Ledger }

func (unreadable) List() ([]*run.Run, error) { return nil, errors.New("ledger: permission denied") }

// A ledger that can't be read counts as a tools rerun: it comes last
// rather than run past the idle check and the boxes' turn.
func TestAnUnreadableLedgerIsAToolsRerun(t *testing.T) {
	if !ToolsRerun(unreadable{store.NewMemory()}, sha, "refs/heads/main", "inputs-now") {
		t.Error("an unreadable ledger let a rerun through")
	}
}
