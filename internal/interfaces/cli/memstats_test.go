package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// `kiln status --stats` shows the gate's peak memory (#192): the largest
// process of each gate, trusted runs and untrusted ones apart, and how many
// gates had no figure. In words and in JSON.
func TestStatusStatsShowsTheGatesPeakMemory(t *testing.T) {
	repo := repoWith(t, "")
	ledger := store.NewFile(filepath.Join(repo.Dir, ".kiln", "state.json"))
	now := time.Now().UTC().Truncate(time.Second)
	const mib = 1 << 20
	for i, c := range []struct {
		peak      int64
		untrusted bool
	}{{200 * mib, false}, {1536 * mib, false}, {4000 * mib, true}, {0, false}} {
		r := &run.Run{
			ID: string(rune('a' + i)), SHA: strings.Repeat(string(rune('a'+i)), 40), Ref: "refs/heads/main", Repo: "o/r",
			Event: "push", Phase: run.PhaseSucceeded,
			StartedAt: now.Add(-time.Duration(i+2) * time.Minute), FinishedAt: now.Add(-time.Duration(i+1) * time.Minute),
			Timing: &run.Timing{Warden: "30s", PeakRSS: c.peak, PeakRSSUntrusted: c.untrusted},
		}
		if err := ledger.Save(r); err != nil {
			t.Fatal(err)
		}
	}

	text, errOut, code := capture(t, "status", "--stats", "--window", "1h")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	for _, want := range []string{
		"  memory     p50 200 MiB, p90 1.5 GiB, max 1.5 GiB over 2 gates (the largest process of each, as the kernel " +
			"counted it: not the sum, and no containers)\n",
		"  memory     untrusted runs: p50 3.9 GiB, p90 3.9 GiB, max 3.9 GiB over 1 gate\n",
		"  memory     1 gate without a figure\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}

	out, _, _ := capture(t, "status", "--stats", "--window", "1h", "--json")
	var got struct {
		Memory          memoryJSON `json:"memory"`
		UntrustedMemory memoryJSON `json:"untrusted_memory"`
		MemoryUnknown   int        `json:"memory_unknown"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got.Memory != (memoryJSON{Runs: 2, P50: 200 * mib, P90: 1536 * mib, Max: 1536 * mib}) ||
		got.UntrustedMemory.Runs != 1 || got.MemoryUnknown != 1 {
		t.Errorf("%+v\n%s", got, out)
	}
}

// A run shows its gate's peak memory, marked when a run without secrets
// reported it.
func TestStatusShowsARunsPeakMemory(t *testing.T) {
	for _, c := range []struct {
		untrusted bool
		want      string
	}{
		{false, "memory  peak 700 MiB (the gate's largest process)\n"},
		{true, "memory  peak 700 MiB (the gate's largest process; a run without secrets)\n"},
	} {
		var out bytes.Buffer
		printStatus(IO{Out: &out, Err: &out}, &run.Run{
			ID: "r1", SHA: strings.Repeat("a", 40), Ref: "refs/heads/main", Phase: run.PhaseSucceeded,
			Timing: &run.Timing{Warden: "30s", PeakRSS: 700 << 20, PeakRSSUntrusted: c.untrusted},
		})
		if !strings.Contains(out.String(), c.want) {
			t.Errorf("status lacks %q:\n%s", c.want, out.String())
		}
	}
}
