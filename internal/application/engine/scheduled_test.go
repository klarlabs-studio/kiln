package engine

import (
	"context"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// recordingTasks keeps every request a scheduled run makes.
type recordingTasks struct {
	scriptedTasks
	runs     []ports.TaskRequest
	proposed []ports.TaskRequest
}

func (r *recordingTasks) Run(_ context.Context, req ports.TaskRequest) ports.TaskResult {
	r.runs = append(r.runs, req)
	return ports.TaskResult{Name: req.Name}
}

func (r *recordingTasks) Propose(
	_ context.Context, req ports.TaskRequest, _ config.PullRequest, _ ports.PullProposer,
) (ports.Proposal, error) {
	r.proposed = append(r.proposed, req)
	return ports.Proposal{}, nil
}

func runScheduled(t *testing.T, tasks ...config.NamedTask) *recordingTasks {
	t.Helper()
	h := newHarness(t)
	rec := &recordingTasks{}
	h.engine.Tasks = rec
	h.engine.Worktrees = inPlace{}
	// The watch loop passes no event: a schedule is not a forge event.
	r := req(t, "", false, "refs/heads/main")
	if _, err := h.engine.RunScheduled(t.Context(), r, tasks); err != nil {
		t.Fatalf("RunScheduled: %v", err)
	}
	return rec
}

var (
	scan = config.NamedTask{Name: "scan", Task: config.Task{
		On: []string{config.ScheduleEvent}, Run: "make mutate",
	}}
	remediate = config.NamedTask{Name: "remediate", Task: config.Task{
		On: []string{config.ScheduleEvent}, Run: "nox remediate --fix",
		PullRequest: &config.PullRequest{Branch: "kiln/nox-remediate", Title: "chore: remediate"},
	}}
)

// A schedule is not evidence that anything changed, and it is not a push.
// The write credential is a capability of the task that opens a pull
// request, not of the tick: a scan due in the same tick as a remediator
// must not see it (audit M3).
func TestScheduledSecretsBelongToTheProposingTaskOnly(t *testing.T) {
	rec := runScheduled(t, scan, remediate)

	got := map[string]isolation.Policy{}
	for _, r := range rec.runs {
		got[r.Name] = r.Policy
	}
	if len(got) != 2 {
		t.Fatalf("ran %v, want scan and remediate", rec.runs)
	}
	if got["scan"].Secrets {
		t.Error("a scheduled scan saw the write credential")
	}
	if !got["remediate"].Secrets {
		t.Error("the proposing task lost the credential it pushes with")
	}
	for name, p := range got {
		if p.Publish || p.Skip {
			t.Errorf("%s: a schedule granted push authority: %+v", name, p)
		}
		// The schedule runs the operator's own tracked branch, never a
		// fork head, so its installed dependencies are the repository's.
		if !p.Dependencies {
			t.Errorf("%s: lost the operator's dependency dirs", name)
		}
	}
	if len(rec.proposed) != 1 || !rec.proposed[0].Policy.Secrets {
		t.Errorf("proposals %+v, want one for remediate with its credential", rec.proposed)
	}
}

func TestAScheduleOfScansAloneSeesNoSecrets(t *testing.T) {
	rec := runScheduled(t, scan)
	if len(rec.runs) != 1 || rec.runs[0].Policy.Secrets {
		t.Errorf("runs %+v, want one scan without secrets", rec.runs)
	}
}

// The ledger records event "schedule"; the task's KILN_EVENT must say the
// same, so a script can tell a scheduled tick from a push.
func TestScheduledTasksSeeTheScheduleEvent(t *testing.T) {
	rec := runScheduled(t, scan, remediate)
	for _, r := range append(rec.runs, rec.proposed...) {
		if r.Event != config.ScheduleEvent {
			t.Errorf("%s: event %q, want %q", r.Name, r.Event, config.ScheduleEvent)
		}
	}
}
