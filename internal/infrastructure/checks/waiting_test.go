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

// checkRunsAPI keeps check runs the way GitHub does, for one commit: the
// newest of a name is the one ?filter=latest lists.
type checkRunsAPI struct {
	mu   sync.Mutex
	runs []map[string]any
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
	case req.Method == http.MethodPatch:
		id, _ := strconv.Atoi(req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:])
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		a.runs[id-1]["status"] = body["status"]
		w.WriteHeader(http.StatusOK)
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/check-runs"):
		var latest []map[string]any
		for i := len(a.runs) - 1; i >= 0; i-- {
			if a.runs[i]["name"] == req.URL.Query().Get("check_name") {
				latest = append(latest, a.runs[i])
				break
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(latest), "check_runs": latest})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// A commit that waits across ticks, each its own process, keeps one check:
// every tick says what it waits for on the same one, and the verdict
// concludes it. None is left in progress (#413 review).
func TestAWaitAcrossTicksKeepsOneCheck(t *testing.T) {
	api := &checkRunsAPI{}
	tick := func() *GitHub { return testReporter(t, api.serve) }
	if err := tick().Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "first tick"); err != nil {
		t.Fatal(err)
	}
	if err := tick().Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "second tick"); err != nil {
		t.Fatal(err)
	}
	if err := tick().Complete(t.Context(), ports.NameProve, "abc", ports.ConclusionSuccess, "built", "from its statement"); err != nil {
		t.Fatal(err)
	}
	if len(api.runs) != 1 || api.runs[0]["status"] != "completed" {
		t.Errorf("check runs: %v, want exactly one, completed", api.runs)
	}
}

// A concluded check is not reopened: a later run of the commit opens a new
// one, as before.
func TestAConcludedCheckIsNotReused(t *testing.T) {
	api := &checkRunsAPI{}
	tick := func() *GitHub { return testReporter(t, api.serve) }
	if err := tick().Complete(t.Context(), ports.NameProve, "abc", ports.ConclusionFailure, "refused", "x"); err != nil {
		t.Fatal(err)
	}
	if err := tick().Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "y"); err != nil {
		t.Fatal(err)
	}
	if len(api.runs) != 2 || api.runs[0]["status"] != "completed" || api.runs[1]["status"] != "in_progress" {
		t.Errorf("check runs: %v, want the concluded one left and a new one waiting", api.runs)
	}
}
