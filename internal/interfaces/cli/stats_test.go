package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// #192: `kiln status --stats` summarises the ledger over a window: results,
// verified per hour, p50/p90 from discovery to a verified result, runner
// minutes per result, retries and the inconclusive rate.
func TestStatusStatsSummarisesTheLedger(t *testing.T) {
	repo := repoWith(t, "")
	ledger := store.NewFile(filepath.Join(repo.Dir, ".kiln", "state.json"))
	now := time.Now().UTC().Truncate(time.Second)
	save := func(id, sha string, discovered, start, end time.Duration, phase run.Phase) {
		t.Helper()
		r := &run.Run{
			ID: id, SHA: sha, Ref: "refs/heads/main", Repo: "o/r", Event: "push", Phase: phase,
			StartedAt: now.Add(-start), FinishedAt: now.Add(-end),
			Timing: &run.Timing{Discovered: now.Add(-discovered).Format(time.RFC3339)},
		}
		if phase == run.PhaseFailed {
			r.Cause = run.CauseCommit
		}
		if err := ledger.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	// Two verified results, 20 and 40 minutes from discovery; one failed.
	save("a", "aaa", 60*time.Minute, 50*time.Minute, 40*time.Minute, run.PhaseSucceeded)
	save("b", "bbb", 120*time.Minute, 100*time.Minute, 80*time.Minute, run.PhaseSucceeded)
	save("c", "ccc", 30*time.Minute, 30*time.Minute, 10*time.Minute, run.PhaseFailed)
	// Outside a 4h window.
	save("d", "ddd", 10*time.Hour, 10*time.Hour, 9*time.Hour, run.PhaseSucceeded)

	out, errOut, code := capture(t, "status", "--stats", "--window", "4h", "--json")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	var got struct {
		Results, Verified int
		PerHour           float64 `json:"per_hour"`
		P50, P90          string
		Runner            float64 `json:"runner_minutes_per_result"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got.Results != 3 || got.Verified != 2 || got.PerHour != 0.5 || got.P50 != "20m0s" || got.P90 != "40m0s" {
		t.Errorf("%+v\n%s", got, out)
	}
	if got.Runner != 50.0/3 {
		t.Errorf("runner minutes per result %v, want %v", got.Runner, 50.0/3)
	}

	text, _, code := capture(t, "status", "--stats", "--window", "4h")
	if code != ExitOK || !strings.Contains(text, "p50 20m0s") || !strings.Contains(text, "p90 40m0s") {
		t.Errorf("text:\n%s", text)
	}
}

// --box all summarises every installed box and the machine, reading their
// ledgers as files and nothing else of them.
func TestStatusStatsCoversEveryBoxAndTheMachine(t *testing.T) {
	repoWith(t, "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	fakeBox(t, home, "app", "https://github.com/acme/app.git")
	fakeBox(t, home, "other", "https://github.com/acme/other.git")

	out, errOut, code := capture(t, "status", "--stats", "--box", "all", "--json")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	var got struct {
		Boxes   []struct{ Box string }
		Machine struct{ Box string }
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if len(got.Boxes) != 2 || got.Machine.Box != "machine" {
		t.Errorf("%+v", got)
	}
}
