package checks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

const ourApp = 4242

// A merge's first parent stands green only when every prove check of this
// box's own App on it concluded success, and the merge itself carries no
// failed one of ours; any other answer, or none in
// time, is a full gate (accept, re-attested notes).
func TestAParentIsGreenOnlyByOurOwnProveCheck(t *testing.T) {
	type run = map[string]any
	ours := func(status, conclusion string) []run {
		return []run{{"id": 1, "name": ports.NameProve, "status": status, "conclusion": conclusion, "app": run{"id": ourApp}}}
	}
	for name, tc := range map[string]struct {
		runs      []run
		mergeRuns []run
		noTotal   bool
		// mergeNoTotal: the merge's own list comes back without its total.
		mergeNoTotal bool
		// mergeRaw is the merge's reply as sent, when set.
		mergeRaw string
		status   int
		hang     bool
		appID    int64
		green    bool
	}{
		"the merge itself failed before":   {runs: ours("completed", "success"), mergeRuns: ours("completed", "failure"), appID: ourApp},
		"the merge's own gate in progress": {runs: ours("completed", "success"), mergeRuns: ours("in_progress", ""), appID: ourApp, green: true},
		"two of the merge's checks running": {runs: ours("completed", "success"),
			mergeRuns: []run{{"id": 7, "name": ports.NameProve, "status": "in_progress", "app": run{"id": ourApp}},
				{"id": 8, "name": ports.NameProve, "status": "queued", "app": run{"id": ourApp}}}, appID: ourApp},
		"the same check twice": {runs: append(ours("completed", "success"), ours("completed", "success")...), appID: ourApp},
		"a check with no id":   {runs: []run{{"name": ports.NameProve, "status": "completed", "conclusion": "success", "app": run{"id": ourApp}}}, appID: ourApp},
		"a parent check for another commit": {runs: []run{{"id": 1, "name": ports.NameProve, "status": "completed", "conclusion": "success",
			"app": run{"id": ourApp}, "head_sha": strings.Repeat("9", 40)}}, appID: ourApp},
		"the merge's reply without check_runs":     {runs: ours("completed", "success"), mergeRaw: `{"total_count":0}`, appID: ourApp},
		"the merge's reply with null check_runs":   {runs: ours("completed", "success"), mergeRaw: `{"total_count":0,"check_runs":null}`, appID: ourApp},
		"the merge's check running with a failure": {runs: ours("completed", "success"), mergeRuns: ours("in_progress", "failure"), appID: ourApp},
		"a parent check without its App": {runs: append(ours("completed", "success"),
			run{"id": 2, "name": ports.NameProve, "status": "completed", "conclusion": "failure"}), appID: ourApp},
		"the merge's check failed with no status":  {runs: ours("completed", "success"), mergeRuns: ours("", "failure"), appID: ourApp},
		"the merge's empty list without its total": {runs: ours("completed", "success"), mergeRuns: []run{}, mergeNoTotal: true, appID: ourApp},
		"a list without its total":                 {runs: ours("completed", "success"), noTotal: true, appID: ourApp},
		"green by our App":                         {runs: ours("completed", "success"), appID: ourApp, green: true},
		"green after a red of ours": {runs: append(ours("completed", "success"),
			run{"id": 2, "name": ports.NameProve, "status": "completed", "conclusion": "failure", "app": run{"id": ourApp}}), appID: ourApp},
		"green by somebody else": {runs: []run{{"id": 1, "name": ports.NameProve, "status": "completed", "conclusion": "success", "app": run{"id": 7}}}, appID: ourApp},
		"red":                    {runs: ours("completed", "failure"), appID: ourApp},
		"neutral":                {runs: ours("completed", "neutral"), appID: ourApp},
		"pending":                {runs: ours("in_progress", ""), appID: ourApp},
		"none":                   {runs: []run{}, appID: ourApp},
		"the lookup fails":       {status: http.StatusInternalServerError, appID: ourApp},
		"the lookup hangs":       {runs: ours("completed", "success"), hang: true, appID: ourApp},
		"no App id known":        {runs: ours("completed", "success")},
	} {
		t.Run(name, func(t *testing.T) {
			repo := gittest.New(t)
			parent := repo.Commit("first", "a.txt", "one\n")
			merge := repo.Commit("second", "a.txt", "two\n")
			var asked string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				runs, noTotal := tc.runs, tc.noTotal
				if strings.Contains(r.URL.Path, merge) && tc.mergeRaw != "" {
					_, _ = w.Write([]byte(tc.mergeRaw))
					return
				}
				if strings.Contains(r.URL.Path, merge) {
					runs, noTotal = tc.mergeRuns, tc.mergeNoTotal
				} else {
					asked = r.URL.String()
				}
				if runs == nil {
					runs = []run{} // GitHub's "none" is an empty list
				}
				// Each check names the commit it is for: the one asked
				// about, unless the case says another.
				for _, cr := range runs {
					if _, ok := cr["head_sha"]; !ok {
						cr["head_sha"] = commitIn(r.URL.Path)
					}
				}
				if tc.hang {
					time.Sleep(2 * time.Second)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				reply := map[string]any{"total_count": len(runs), "check_runs": runs}
				if noTotal {
					delete(reply, "total_count")
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			t.Cleanup(srv.Close)
			c := github.NewClient("tok", github.Repo{Owner: "o", Name: "r"}, obs.Discard())
			c.BaseURL, c.Attempts = srv.URL, 1
			g := &ParentGate{Client: c, AppID: tc.appID, Runner: execx.NewSystem(), Timeout: 300 * time.Millisecond}

			green, why := g.GateGreen(t.Context(), repo.Dir, merge)
			if green != tc.green || (!green && why == "") {
				t.Fatalf("green %v (%q), want %v", green, why, tc.green)
			}
			if tc.green && (!strings.Contains(asked, parent) || !strings.Contains(asked, "app_id=4242") || !strings.Contains(asked, "filter=all")) {
				t.Errorf("asked %s, want the parent %s by our App", asked, parent)
			}
		})
	}
}

// stalledGit is a git that answers only once its context ends.
type stalledGit struct{}

func (stalledGit) Run(ctx context.Context, _ execx.Cmd) (execx.Result, error) {
	<-ctx.Done()
	return execx.Result{}, ctx.Err()
}

func (stalledGit) LookPath(name string) (string, error) { return name, nil }

// Reading the merge's parent is bounded like the forge's answers: a git
// that stalls ends in an error, and the full gate runs.
func TestReadingTheParentIsBounded(t *testing.T) {
	g := &ParentGate{Runner: stalledGit{}, Timeout: 50 * time.Millisecond}
	done := make(chan error, 1)
	go func() {
		_, err := g.FirstParent(context.Background(), t.TempDir(), strings.Repeat("a", 40))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a stalled read gave a parent")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading the parent did not end")
	}
}

// commitIn is the commit id in a check-runs path.
func commitIn(path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if p == "commits" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// What the forge says is never printed as it came: a status with control
// characters is said without them.
func TestAForgeStatusIsNeverPrintedRaw(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "one\n")
	merge := repo.Commit("second", "a.txt", "two\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "check_runs": []map[string]any{{
			"id": 1, "name": ports.NameProve, "status": "completed\x1b[2J\nok", "conclusion": "failure",
			"app": map[string]any{"id": 4242}, "head_sha": commitIn(r.URL.Path)}}})
	}))
	defer srv.Close()
	c := github.NewClient("tok", github.Repo{Owner: "o", Name: "r"}, obs.Discard())
	c.BaseURL, c.Attempts = srv.URL, 1
	g := &ParentGate{Client: c, AppID: 4242, Runner: execx.NewSystem(), Timeout: 300 * time.Millisecond}
	green, why := g.GateGreen(t.Context(), repo.Dir, merge)
	if green || strings.ContainsAny(why, "\x1b\n") {
		t.Errorf("green %v, why %q: want refused, said without control characters", green, why)
	}
}
