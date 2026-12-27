package checks

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// checkRunsAPI keeps check runs the way GitHub does, for one commit.
type checkRunsAPI struct {
	mu   sync.Mutex
	runs []map[string]any
	// broken fails every request but a create.
	broken bool
}

func (a *checkRunsAPI) serve(w http.ResponseWriter, req *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/check-runs"):
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		run := map[string]any{"id": len(a.runs) + 1, "name": body["name"], "status": body["status"]}
		a.runs = append(a.runs, run)
		_ = json.NewEncoder(w).Encode(run)
	case req.Method == http.MethodPatch && !a.broken:
		id, _ := strconv.Atoi(req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:])
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		a.runs[id-1]["status"] = body["status"]
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusInternalServerError)
	}
}

// A commit that waits across ticks, each its own process, keeps the one
// check its first wait opened: every tick says what it waits for on the
// check the last run held, and the verdict concludes it. None is left in
// progress, and no other check is touched (#413 review).
func TestAWaitAcrossTicksKeepsOneCheck(t *testing.T) {
	api := &checkRunsAPI{}
	tick := func() *GitHub { return testReporter(t, api.serve) }
	held, err := tick().WaitOn(t.Context(), ports.NameProve, "abc", "", "Waiting for a source proof", "first tick")
	if err != nil || held == "" {
		t.Fatalf("opened %q, %v", held, err)
	}
	again, err := tick().WaitOn(t.Context(), ports.NameProve, "abc", held, "Waiting for a source proof", "second tick")
	if err != nil || again != held {
		t.Fatalf("second tick on %q, %v; want %q", again, err, held)
	}
	if err := tick().ConcludeOn(t.Context(), ports.NameProve, "abc", held, ports.ConclusionSuccess, "built", "y"); err != nil {
		t.Fatal(err)
	}
	if len(api.runs) != 1 || api.runs[0]["status"] != "completed" {
		t.Errorf("check runs: %v, want exactly one, completed", api.runs)
	}
}

// Another run's check of the same name on the commit is never touched: a
// wait and a verdict work on the held check only.
func TestAnotherRunsCheckIsLeftAlone(t *testing.T) {
	api := &checkRunsAPI{runs: []map[string]any{{"id": 1, "name": ports.NameProve, "status": "in_progress"}}}
	g := testReporter(t, api.serve)
	held, err := g.WaitOn(t.Context(), ports.NameProve, "abc", "", "Waiting for a source proof", "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.ConcludeOn(t.Context(), ports.NameProve, "abc", held, ports.ConclusionSuccess, "built", "y"); err != nil {
		t.Fatal(err)
	}
	if len(api.runs) != 2 || api.runs[0]["status"] != "in_progress" || api.runs[1]["status"] != "completed" {
		t.Errorf("check runs: %v, want the other left in progress and the held one concluded", api.runs)
	}
}

// A wait on the held check that fails keeps it held: the next tick says
// it again on the same check, never a new one.
func TestAFailedWaitKeepsTheHeldCheck(t *testing.T) {
	api := &checkRunsAPI{runs: []map[string]any{{"id": 1, "name": ports.NameProve, "status": "in_progress"}}, broken: true}
	got, err := testReporter(t, api.serve).WaitOn(t.Context(), ports.NameProve, "abc", "1", "Waiting for a source proof", "x")
	if err == nil || got != "1" || len(api.runs) != 1 {
		t.Errorf("held %q, err %v, %d checks; want check 1 kept, the failure said, none opened", got, err, len(api.runs))
	}
}
