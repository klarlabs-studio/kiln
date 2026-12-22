package cli

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/domain/runstats"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// statsJSON is a summary as `kiln status --stats --json` prints it.
type statsJSON struct {
	Box              string         `json:"box,omitempty"`
	From             time.Time      `json:"from"`
	To               time.Time      `json:"to"`
	Results          int            `json:"results"`
	Verified         int            `json:"verified"`
	Superseded       int            `json:"superseded"`
	PerHour          float64        `json:"per_hour"`
	P50              string         `json:"p50"`
	P90              string         `json:"p90"`
	RunnerPerResult  float64        `json:"runner_minutes_per_result"`
	Attempts         int            `json:"attempts"`
	Retries          int            `json:"retries"`
	InconclusiveRate float64        `json:"inconclusive_rate"`
	ByOutcome        map[string]int `json:"by_outcome"`
	Triggers         map[string]int `json:"triggers"`
}

func toStatsJSON(box string, s runstats.Summary) statsJSON {
	by := map[string]int{}
	for o, n := range s.ByOutcome {
		by[string(o)] = n
	}
	return statsJSON{
		Box: box, From: s.From, To: s.To, Results: s.Results, Verified: s.Verified,
		Superseded: s.Superseded,
		PerHour:    s.PerHour, P50: s.P50.String(), P90: s.P90.String(),
		RunnerPerResult: s.RunnerMinutesPerResult, Attempts: s.Attempts, Retries: s.Retries,
		InconclusiveRate: s.InconclusiveRate, ByOutcome: by, Triggers: s.Triggers,
	}
}

// runStats is `kiln status --stats` (#192): read-only arithmetic over one
// ledger, or with --box all over every installed box's and the machine's.
func runStats(ctx context.Context, io IO, dir, box string, window time.Duration, asJSON bool) error {
	if window <= 0 {
		return failWith(ExitUsage, "--window must be positive, got %s", window)
	}
	to := time.Now().UTC()
	from := to.Add(-window)
	if box != "all" {
		ledger, err := ledgerFor(ctx, dir, box)
		if err != nil {
			return err
		}
		runs, err := ledger.List()
		if err != nil {
			return wrapExit(ExitError, err)
		}
		s := runstats.Summarize(runs, from, to)
		if asJSON {
			return writeJSON(io, toStatsJSON("", s))
		}
		printStats(io, "", s)
		return nil
	}

	boxes, err := discoverBoxes()
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	var all []*run.Run
	var out []statsJSON
	for _, b := range boxes {
		runs, err := store.NewFile(b.Ledger).List()
		if err != nil {
			io.errf("%s: %v\n", b.Name, err)
			continue
		}
		all = append(all, runs...)
		s := runstats.Summarize(runs, from, to)
		if asJSON {
			out = append(out, toStatsJSON(b.Name, s))
		} else {
			printStats(io, b.Name, s)
		}
	}
	machine := runstats.Summarize(all, from, to)
	if asJSON {
		return writeJSON(io, struct {
			Boxes   []statsJSON `json:"boxes"`
			Machine statsJSON   `json:"machine"`
		}{out, toStatsJSON("machine", machine)})
	}
	printStats(io, "machine", machine)
	return nil
}

func printStats(io IO, name string, s runstats.Summary) {
	if name != "" {
		io.printf("%s\n", name)
	}
	io.printf("  window     %s to %s\n", s.From.Format(time.RFC3339), s.To.Format(time.RFC3339))
	io.printf("  results    %d (%d verified, %.2f per hour)\n", s.Results, s.Verified, s.PerHour)
	if s.Superseded > 0 {
		io.printf("  superseded %d (head moved on: no result, their runs counted as cost)\n", s.Superseded)
	}
	io.printf("  to result  p50 %s, p90 %s (from discovery to a verified result)\n", s.P50, s.P90)
	io.printf("  runner     %.1f min per result\n", s.RunnerMinutesPerResult)
	io.printf("  attempts   %d (%d retries, %.0f%% inconclusive)\n", s.Attempts, s.Retries, 100*s.InconclusiveRate)
	if len(s.ByOutcome) > 0 {
		var parts []string
		for o, n := range s.ByOutcome {
			parts = append(parts, fmt.Sprintf("%s %d", o, n))
		}
		sort.Strings(parts)
		io.printf("  outcomes   %s\n", strings.Join(parts, ", "))
	}
	if len(s.Triggers) > 0 {
		var parts []string
		for t, n := range s.Triggers {
			parts = append(parts, fmt.Sprintf("%s %d", t, n))
		}
		sort.Strings(parts)
		io.printf("  triggers   %s (why each attempt ran)\n", strings.Join(parts, ", "))
	}
}
