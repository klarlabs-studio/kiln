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
	// broken fails every lookup.
	broken bool
}

// kilnApp is the app id kiln's own check runs carry.
const kilnApp = 42

// kilnReporter is a reporter for kiln's own app, over api.
func kilnReporter(t *testing.T, api *checkRunsAPI) *GitHub {
	g := testReporter(t, api.serve)
	g.Client.AppID = "42"
	return g
}

func (a *checkRunsAPI) serve(w http.ResponseWriter, req *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/check-runs"):
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		run := map[string]any{"id": len(a.runs) + 1, "name": body["name"], "status": body["status"],
			"app": map[string]any{"id": kilnApp}}
		a.runs = append(a.runs, run)
		_ = json.NewEncoder(w).Encode(run)
	case req.Method == http.MethodPatch:
		id, _ := strconv.Atoi(req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:])
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		a.runs[id-1]["status"] = body["status"]
		w.WriteHeader(http.StatusOK)
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/check-runs"):
		if a.broken {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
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
	tick := func() *GitHub { return kilnReporter(t, api) }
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
	tick := func() *GitHub { return kilnReporter(t, api) }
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

// Only kiln's own check is taken up: one another app runs under the same
// name, in progress, is left alone and kiln opens its own. With no app id
// of its own, kiln takes up none.
func TestOnlyKilnsOwnCheckIsTakenUp(t *testing.T) {
	for name, c := range map[string]struct {
		theirs int
		ours   string
	}{
		"another app's run":        {theirs: 7, ours: "42"},
		"kiln knows no app of its": {theirs: 42, ours: ""},
	} {
		t.Run(name, func(t *testing.T) {
			api := &checkRunsAPI{runs: []map[string]any{{"id": 1, "name": ports.NameProve, "status": "in_progress",
				"app": map[string]any{"id": c.theirs}}}}
			g := testReporter(t, api.serve)
			g.Client.AppID = c.ours
			if err := g.Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "x"); err != nil {
				t.Fatal(err)
			}
			if len(api.runs) != 2 || api.runs[0]["status"] != "in_progress" {
				t.Errorf("check runs: %v, want the other left alone and kiln's own opened", api.runs)
			}
		})
	}
}

// A lookup that fails is no answer: a wait opens nothing and says so, the
// next tick asks again; a verdict is concluded on a new check, since it
// matters more than one check too many.
func TestAFailedLookupIsNoAnswer(t *testing.T) {
	api := &checkRunsAPI{broken: true}
	if err := kilnReporter(t, api).Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "x"); err == nil {
		t.Error("a wait after a failed lookup said nothing went wrong")
	}
	if len(api.runs) != 0 {
		t.Errorf("a wait after a failed lookup opened %v", api.runs)
	}
	if err := kilnReporter(t, api).Complete(t.Context(), ports.NameProve, "abc", ports.ConclusionSuccess, "built", "y"); err != nil {
		t.Fatal(err)
	}
	if len(api.runs) != 1 || api.runs[0]["status"] != "completed" {
		t.Errorf("check runs: %v, want one, concluded", api.runs)
	}
}

// GitHub also takes an app's client ID, letters, where kiln names its app:
// that is no app id a check run carries, so kiln takes up nothing and asks
// nothing, and a wait still opens its check.
func TestAnAppIdThatIsNoNumberTakesUpNothing(t *testing.T) {
	api := &checkRunsAPI{broken: true, runs: []map[string]any{{"id": 1, "name": ports.NameProve, "status": "in_progress",
		"app": map[string]any{"id": kilnApp}}}}
	g := testReporter(t, api.serve)
	g.Client.AppID = "Iv23liAbCdEfGh"
	if err := g.Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "x"); err != nil {
		t.Fatalf("a wait with a client ID for an app id: %v", err)
	}
	if len(api.runs) != 2 {
		t.Errorf("check runs: %v, want kiln's own opened", api.runs)
	}
}

// A check another process concluded is never reopened through the id this
// process cached: a wait looks the commit's check up again.
func TestAWaitDoesNotReopenACheckAnotherProcessConcluded(t *testing.T) {
	api := &checkRunsAPI{}
	g := kilnReporter(t, api)
	if err := g.Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "first"); err != nil {
		t.Fatal(err)
	}
	// Another process concludes it.
	if err := kilnReporter(t, api).Complete(t.Context(), ports.NameProve, "abc", ports.ConclusionFailure, "refused", "x"); err != nil {
		t.Fatal(err)
	}
	if err := g.Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "again"); err != nil {
		t.Fatal(err)
	}
	if len(api.runs) != 2 || api.runs[0]["status"] != "completed" || api.runs[1]["status"] != "in_progress" {
		t.Errorf("check runs: %v, want the concluded one left and a new one waiting", api.runs)
	}
}

// A verdict goes to the commit's open check: when another process
// concluded the one this process cached and opened a new one, the verdict
// concludes the new one, and the old stays as it was.
func TestAVerdictGoesToTheOpenCheck(t *testing.T) {
	api := &checkRunsAPI{}
	g := kilnReporter(t, api)
	if err := g.Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "first"); err != nil {
		t.Fatal(err)
	}
	other := kilnReporter(t, api)
	if err := other.Complete(t.Context(), ports.NameProve, "abc", ports.ConclusionFailure, "refused", "x"); err != nil {
		t.Fatal(err)
	}
	if err := kilnReporter(t, api).Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "new"); err != nil {
		t.Fatal(err)
	}
	if err := g.Complete(t.Context(), ports.NameProve, "abc", ports.ConclusionSuccess, "built", "y"); err != nil {
		t.Fatal(err)
	}
	if len(api.runs) != 2 || api.runs[0]["status"] != "completed" || api.runs[1]["status"] != "completed" {
		t.Errorf("check runs: %v, want both concluded, the verdict on the second", api.runs)
	}
}

// A check this process started is its own: its verdict concludes it, with
// no lookup, whatever other check of the name the commit has, also when
// the lookup would fail.
func TestAStartedCheckIsConcludedAsItself(t *testing.T) {
	api := &checkRunsAPI{}
	first, second := kilnReporter(t, api), kilnReporter(t, api)
	if err := first.Start(t.Context(), ports.NameProve, "abc"); err != nil {
		t.Fatal(err)
	}
	if err := second.Start(t.Context(), ports.NameProve, "abc"); err != nil {
		t.Fatal(err)
	}
	api.broken = true
	if err := first.Complete(t.Context(), ports.NameProve, "abc", ports.ConclusionSuccess, "passed", "x"); err != nil {
		t.Fatal(err)
	}
	if len(api.runs) != 2 || api.runs[0]["status"] != "completed" || api.runs[1]["status"] != "in_progress" {
		t.Errorf("check runs: %v, want the first concluded and the second left to its own run", api.runs)
	}
}

// A taken-up check whose lookup fails at the verdict is concluded as the
// one held, not left open beside a new one.
func TestATakenUpCheckIsConcludedWhenTheLookupFails(t *testing.T) {
	api := &checkRunsAPI{}
	g := kilnReporter(t, api)
	if err := g.Wait(t.Context(), ports.NameProve, "abc", "Waiting for a source proof", "x"); err != nil {
		t.Fatal(err)
	}
	api.broken = true
	if err := g.Complete(t.Context(), ports.NameProve, "abc", ports.ConclusionSuccess, "built", "y"); err != nil {
		t.Fatal(err)
	}
	if len(api.runs) != 1 || api.runs[0]["status"] != "completed" {
		t.Errorf("check runs: %v, want the one held concluded", api.runs)
	}
}
