package ports

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The status stays red, deliberately: a commit whose gate never ran has not
// been gated, and ConclusionNeutral posts as a *success* commit status, which
// would show an unverified commit green. What has to change is what it says.
func TestProveSummarySaysTheGateCouldNotRun(t *testing.T) {
	err := fmt.Errorf("%w: exit 78", ErrToolMissing)

	conclusion, title, body := ProveSummary(false, "", err)

	if conclusion != ConclusionFailure {
		t.Errorf("conclusion = %v, want failure: an ungated commit must not read as passing", conclusion)
	}
	if strings.Contains(title, "gate failed") {
		t.Errorf("title = %q — nothing looked at the change, so it did not fail", title)
	}
	if !strings.Contains(title, "could not run") {
		t.Errorf("title = %q, want it to say the gate could not run", title)
	}
	if !strings.Contains(body, "78") {
		t.Errorf("body dropped the detail an operator needs:\n%s", body)
	}
}

// A gate that failed while the machine was oversubscribed stays red, like any
// commit that has not passed, but it says the result is inconclusive and that
// kiln retries, so nobody goes looking for a bug in the change.
func TestProveSummarySaysAnOverloadedResultIsInconclusive(t *testing.T) {
	err := fmt.Errorf("%w (load peaked at 7.0 per core): %w", ErrOversubscribed, ErrGateFailed)

	conclusion, title, body := ProveSummary(false, "", err)

	if conclusion != ConclusionFailure {
		t.Errorf("conclusion = %v, want failure", conclusion)
	}
	if strings.Contains(title, "gate failed") || !strings.Contains(title, "inconclusive") {
		t.Errorf("title = %q, want it to say the result is inconclusive", title)
	}
	if !strings.Contains(body, "7.0") || !strings.Contains(body, "retries") {
		t.Errorf("body should give the load and say kiln retries:\n%s", body)
	}
}

// A gate kiln retries only daily because it oversubscribes the machine by itself
// stays red and says what fixes it: the gate's parallelism, not the change
// and not the machine (#211).
func TestProveSummaryNamesTheGateWhenItOversubscribesTheMachineItself(t *testing.T) {
	err := fmt.Errorf("%w: 3 gate runs in a row: %w",
		ErrSelfOversubscribed, fmt.Errorf("%w (load peaked at 7.0 per core): %w", ErrOversubscribed, ErrGateFailed))

	conclusion, title, body := ProveSummary(false, "", err)

	if conclusion != ConclusionFailure {
		t.Errorf("conclusion = %v, want failure: an inconclusive is never a pass", conclusion)
	}
	if !strings.Contains(title, "inconclusive") || !strings.Contains(title, "by itself") {
		t.Errorf("title = %q, want it inconclusive and caused by the gate", title)
	}
	for _, want := range []string{"7.0", "only once a day", "parallelism", "go test -p", "kiln run"} {
		if !strings.Contains(body, want) {
			t.Errorf("body should mention %q:\n%s", want, body)
		}
	}
}

func TestProveSummaryStillCallsARejectionAFailure(t *testing.T) {
	conclusion, title, _ := ProveSummary(false, "", errors.New("lint failed"))

	if conclusion != ConclusionFailure || title != "gate failed" {
		t.Errorf("conclusion = %v, title = %q; a real rejection must still say so", conclusion, title)
	}
}

// The check for a commit that predates the task's script stays red. Skipped and
// neutral both satisfy a required check, so either would let a pull request
// based on an old enough commit merge without the check ever running. What
// changes is the claim: the title names the missing file, and the body says
// what to do about it.
func TestANotApplicableTaskCheckStaysRedAndSaysWhy(t *testing.T) {
	err := &NotApplicableError{Task: "build", Path: "scripts/ci/build.sh"}

	conclusion, title, body := TaskSummary(err, false, "")

	if conclusion != ConclusionFailure {
		t.Errorf("conclusion = %v, want failure: skipped would satisfy a required check", conclusion)
	}
	if title != "not applicable: this commit predates scripts/ci/build.sh" {
		t.Errorf("title = %q, want it to name the missing file", title)
	}
	for _, want := range []string{"Rebase", "remove the task"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
}

// An ErrNotApplicable without a path still says not applicable, not "failed".
func TestANotApplicableTaskWithoutAPathStillSaysNotApplicable(t *testing.T) {
	conclusion, title, _ := TaskSummary(fmt.Errorf("%w: build", ErrNotApplicable), false, "")

	if conclusion != ConclusionFailure || !strings.HasPrefix(title, "not applicable") {
		t.Errorf("conclusion = %v, title = %q", conclusion, title)
	}
}

func TestTaskSummaryStillCallsAFailureAFailure(t *testing.T) {
	conclusion, _, _ := TaskSummary(fmt.Errorf("%w: build", ErrTaskFailed), false, "")
	if conclusion != ConclusionFailure {
		t.Errorf("conclusion = %v, want failure", conclusion)
	}
}

// A gate the host failed under is red, as every commit that has not passed
// is, but it says the host failed, not the commit (#298).
// causedHost is a host failure that names its cause, wrapping output that
// must not reach the check.
type causedHost struct{ cause string }

func (c causedHost) Error() string {
	return ErrHostFailed.Error() + " (" + c.cause + "): push https://bot:SECRET@registry: read-only file system"
}
func (c causedHost) Unwrap() []error   { return []error{ErrHostFailed, ErrGateFailed} }
func (c causedHost) HostCause() string { return c.cause }

func TestProveSummarySaysTheHostFailedNotTheCommit(t *testing.T) {
	conclusion, title, summary := ProveSummary(false, "", causedHost{"the container runtime's disk was read-only"})

	if conclusion != ConclusionFailure {
		t.Errorf("conclusion = %q, want failure: an ungated commit must not read green", conclusion)
	}
	if title != "gate inconclusive: the build host failed" {
		t.Errorf("title = %q", title)
	}
	// The cause in the error block, not only in the recovery text, which
	// lists every cause a host failure can have.
	if !strings.Contains(summary, "```\n"+ErrHostFailed.Error()+": the container runtime's disk was read-only\n```") ||
		!strings.Contains(summary, "retries") {
		t.Errorf("summary does not name the cause and the retry:\n%s", summary)
	}
	if strings.Contains(summary, "SECRET") {
		t.Errorf("summary carries the error's text, not only its cause:\n%s", summary)
	}
}

// A host failure that names no cause shows none, and nothing of its text.
func TestProveSummaryOfAHostFailureWithNoCauseShowsNoOutput(t *testing.T) {
	err := fmt.Errorf("%w: push https://bot:SECRET@registry: read-only file system", ErrHostFailed)
	_, _, summary := ProveSummary(false, "", err)
	if strings.Contains(summary, "SECRET") || !strings.Contains(summary, ErrHostFailed.Error()) {
		t.Errorf("summary:\n%s", summary)
	}
}

// A warden killed by a signal reached no verdict (#332): the check stays
// red, like every commit that has not passed, but says the gate was
// inconclusive and kiln retries it, never that the change failed.
func TestProveSummarySaysAKilledWardenReachedNoVerdict(t *testing.T) {
	err := fmt.Errorf("%w: warden: killed by signal 9 (killed)", ErrGateKilled)
	conclusion, title, body := ProveSummary(false, "", err)
	if conclusion != ConclusionFailure {
		t.Errorf("conclusion = %v, want failure: an ungated commit must not read as passing", conclusion)
	}
	if title != "gate inconclusive: warden was killed" {
		t.Errorf("title = %q", title)
	}
	for _, want := range []string{"killed by signal 9 (killed)", "retries", "daily"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
}
