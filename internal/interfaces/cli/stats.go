package cli

import (
	"context"
	"fmt"
	"sort"
	"strconv"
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
	// Steps and UntrustedSteps are --steps (#192): warden's per-step
	// timing, trusted runs and untrusted ones apart.
	Steps          *stepsJSON `json:"steps,omitempty"`
	UntrustedSteps *stepsJSON `json:"untrusted_steps,omitempty"`
	// Memory and UntrustedMemory are the gate's peak memory in bytes (#192),
	// trusted runs and runs without secrets apart; MemoryUnknown the gates
	// that ran without a figure.
	Memory          memoryJSON `json:"memory"`
	UntrustedMemory memoryJSON `json:"untrusted_memory"`
	MemoryUnknown   int        `json:"memory_unknown"`
	// GateStatusLooked and GateStatus are warden's commit status after the
	// passing gates that post it, by what the forge showed (#343).
	GateStatusLooked int            `json:"gate_status_looked"`
	GateStatus       map[string]int `json:"gate_status"`
	// SameTree is ADR 0021's dry count over the window.
	SameTree sameTreeJSON `json:"same_tree"`
}

type memoryJSON struct {
	Runs int   `json:"runs"`
	P50  int64 `json:"p50_bytes"`
	P90  int64 `json:"p90_bytes"`
	Max  int64 `json:"max_bytes"`
}

func toMemoryJSON(m runstats.MemoryStat) memoryJSON {
	return memoryJSON{Runs: m.Runs, P50: m.P50, P90: m.P90, Max: m.Max}
}

type stepsJSON struct {
	Runs             int        `json:"runs"`
	GateFailed       int        `json:"gate_failed"`
	GateInconclusive int        `json:"gate_inconclusive"`
	BatchShare       float64    `json:"batch_share"`
	Steps            []stepJSON `json:"steps"`
}

type stepJSON struct {
	Step             string `json:"step"`
	Runs             int    `json:"runs"`
	Executed         int    `json:"executed"`
	NotExecuted      int    `json:"not_executed"`
	NotReached       int    `json:"not_reached"`
	Advisory         int    `json:"advisory"`
	Failed           int    `json:"failed"`
	Unknown          int    `json:"unknown"`
	GateFailed       int    `json:"gate_failed"`
	GateInconclusive int    `json:"gate_inconclusive"`
	P50              string `json:"p50"`
	P90              string `json:"p90"`
}

func toStepsJSON(s runstats.StepSummary) *stepsJSON {
	out := &stepsJSON{Runs: s.Runs, GateFailed: s.GateFailed, GateInconclusive: s.GateInconclusive,
		BatchShare: s.BatchShare, Steps: []stepJSON{}}
	for _, st := range s.Steps {
		out.Steps = append(out.Steps, stepJSON{Step: st.Step, Runs: st.Runs, Executed: st.Executed,
			NotExecuted: st.NotExecuted, NotReached: st.NotReached, Advisory: st.Advisory, Failed: st.Failed, Unknown: st.Unknown,
			GateFailed:       st.GateFailed,
			GateInconclusive: st.GateInconclusive,
			P50:              st.P50.String(), P90: st.P90.String()})
	}
	return out
}

// statsOptions are kiln status --stats's flags.
type statsOptions struct {
	window time.Duration
	asJSON bool
	steps  bool
}

// summary is one ledger's figures, with its step timing when asked.
func summary(runs []*run.Run, from, to time.Time, steps bool) (runstats.Summary, *runstats.StepSummary, *runstats.StepSummary) {
	s := runstats.Summarize(runs, from, to)
	if !steps {
		return s, nil, nil
	}
	trusted, untrusted := runstats.SummarizeSteps(runs, from, to, false), runstats.SummarizeSteps(runs, from, to, true)
	return s, &trusted, &untrusted
}

func toStatsJSONWith(box string, s runstats.Summary, trusted, untrusted *runstats.StepSummary) statsJSON {
	out := toStatsJSON(box, s)
	if trusted != nil {
		out.Steps, out.UntrustedSteps = toStepsJSON(*trusted), toStepsJSON(*untrusted)
	}
	return out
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
		Memory: toMemoryJSON(s.Memory), UntrustedMemory: toMemoryJSON(s.UntrustedMemory), MemoryUnknown: s.MemoryUnknown,
		GateStatusLooked: s.GateStatusLooked, GateStatus: gateStatusJSON(s.GateStatus),
		SameTree: toSameTreeJSON(s.SameTree),
	}
}

// sameTreeJSON is ADR 0021's dry count: the counted pushes, the ones whose
// parent's proof would have stood in and their gate time, and what stopped
// the others, by condition number.
type sameTreeJSON struct {
	Counted   int            `json:"counted"`
	Would     int            `json:"would_reuse"`
	WouldGate string         `json:"would_save_gate"`
	StoppedBy map[string]int `json:"stopped_by"`
}

func toSameTreeJSON(st runstats.SameTreeStat) sameTreeJSON {
	by := map[string]int{}
	for c, n := range st.StoppedBy {
		by[strconv.Itoa(c)] = n
	}
	return sameTreeJSON{Counted: st.Counted, Would: st.Would, WouldGate: st.WouldGate.String(), StoppedBy: by}
}

// printSameTree says ADR 0021's dry count, when there is one.
func printSameTree(io IO, st runstats.SameTreeStat) {
	if st.Counted == 0 {
		return
	}
	conditions := make([]int, 0, len(st.StoppedBy))
	for c := range st.StoppedBy {
		conditions = append(conditions, c)
	}
	sort.Ints(conditions)
	parts := make([]string, 0, len(conditions))
	for _, c := range conditions {
		parts = append(parts, fmt.Sprintf("condition %d: %d", c, st.StoppedBy[c]))
	}
	stopped := "none stopped"
	if len(parts) > 0 {
		stopped = "stopped by " + strings.Join(parts, ", ")
	}
	io.printf("  same tree  %d of %d trusted pushes would reuse their parent's proof (%s of gate time); %s "+
		"(ADR 0021, counted dry: every gate ran)\n", st.Would, st.Counted, st.WouldGate, stopped)
}

func gateStatusJSON(by map[run.GateStatus]int) map[string]int {
	out := make(map[string]int, len(by))
	for k, n := range by {
		out[string(k)] = n
	}
	return out
}

// runStats is `kiln status --stats` (#192): read-only arithmetic over one
// ledger, or with --box all over every installed box's and the machine's.
func runStats(ctx context.Context, io IO, dir, box string, o statsOptions) error {
	window, asJSON := o.window, o.asJSON
	if window <= 0 {
		return failWith(ExitUsage, "--window must be positive, got %s", window)
	}
	to := time.Now().UTC()
	from := to.Add(-window)
	if box != "all" {
		ledger, _, err := ledgerFor(ctx, dir, box)
		if err != nil {
			return err
		}
		runs, err := ledger.List()
		if err != nil {
			return wrapExit(ExitError, err)
		}
		s, trusted, untrusted := summary(runs, from, to, o.steps)
		if asJSON {
			return writeJSON(io, toStatsJSONWith("", s, trusted, untrusted))
		}
		printStats(io, "", s)
		printSteps(io, trusted, untrusted)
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
		s, trusted, untrusted := summary(runs, from, to, o.steps)
		if asJSON {
			out = append(out, toStatsJSONWith(b.Name, s, trusted, untrusted))
		} else {
			printStats(io, b.Name, s)
			printSteps(io, trusted, untrusted)
		}
	}
	machine, trusted, untrusted := summary(all, from, to, o.steps)
	if asJSON {
		return writeJSON(io, struct {
			Boxes   []statsJSON `json:"boxes"`
			Machine statsJSON   `json:"machine"`
		}{out, toStatsJSONWith("machine", machine, trusted, untrusted)})
	}
	printStats(io, "machine", machine)
	printSteps(io, trusted, untrusted)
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
	printMemory(io, s)
	printGateStatus(io, s)
	printSameTree(io, s.SameTree)
}

// printGateStatus is the count warden ADR 0015 asks for (#343): after how
// many passing gates that post warden's commit status kiln looked for it,
// and what the forge showed.
func printGateStatus(io IO, s runstats.Summary) {
	if s.GateStatusLooked == 0 {
		return
	}
	parts := make([]string, 0, len(s.GateStatus))
	for k, n := range s.GateStatus {
		parts = append(parts, fmt.Sprintf("%s %d", k, n))
	}
	sort.Strings(parts)
	gates := "passing gates"
	if s.GateStatusLooked == 1 {
		gates = "passing gate"
	}
	io.printf("  status     warden's commit status after %d %s that post it: %s\n",
		s.GateStatusLooked, gates, strings.Join(parts, ", "))
}

// printMemory is the gate's peak memory in words (#192): what the figure is,
// and what it is not, on the first line.
func printMemory(io IO, s runstats.Summary) {
	if m := s.Memory; m.Runs > 0 {
		io.printf("  memory     p50 %s, p90 %s, max %s over %s (the largest process of each, as the kernel "+
			"counted it: not the sum, and no containers)\n", sizeOf(m.P50), sizeOf(m.P90), sizeOf(m.Max), gates(m.Runs))
	}
	if m := s.UntrustedMemory; m.Runs > 0 {
		io.printf("  memory     untrusted runs: p50 %s, p90 %s, max %s over %s\n",
			sizeOf(m.P50), sizeOf(m.P90), sizeOf(m.Max), gates(m.Runs))
	}
	if s.MemoryUnknown > 0 {
		io.printf("  memory     %s without a figure\n", gates(s.MemoryUnknown))
	}
}

func gates(n int) string {
	if n == 1 {
		return "1 gate"
	}
	return fmt.Sprintf("%d gates", n)
}

// sizeOf is a byte count as an operator reads it: MiB below a GiB, GiB with
// one decimal from there.
func sizeOf(n int64) string {
	const mib, gib = 1 << 20, 1 << 30
	if n < gib {
		return fmt.Sprintf("%d MiB", (n+mib/2)/mib)
	}
	return fmt.Sprintf("%.1f GiB", float64(n)/gib)
}

// printSteps is --steps in text: trusted runs' figures, slowest step first,
// then untrusted runs' on lines of their own (#192 review).
func printSteps(io IO, trusted, untrusted *runstats.StepSummary) {
	if trusted == nil {
		return
	}
	if trusted.Runs == 0 {
		io.printf("  steps      no runs with warden's step timings in the window (warden v0.49.0 records them)\n")
	} else {
		io.printf("  steps      %d runs with warden's step timings (the gate failed in %d, was inconclusive in %d); "+
			"batches %.0f%% of the Warden phase\n",
			trusted.Runs, trusted.GateFailed, trusted.GateInconclusive, 100*trusted.BatchShare)
		printStepLines(io, trusted.Steps)
	}
	if untrusted.Runs > 0 {
		io.printf("  untrusted runs, apart (their gates report their own figures): %d run%s (the gate failed in %d)\n",
			untrusted.Runs, plural(untrusted.Runs), untrusted.GateFailed)
		printStepLines(io, untrusted.Steps)
	}
}

func printStepLines(io IO, steps []runstats.StepStat) {
	width := 0
	for _, st := range steps {
		width = max(width, len(st.Step))
	}
	for _, st := range steps {
		line := fmt.Sprintf("    %-*s   p50 %s, p90 %s; %d runs: %d executed, %d cached, predicted or skipped, %d not reached",
			width, st.Step, st.P50, st.P90, st.Runs, st.Executed, st.NotExecuted, st.NotReached)
		if st.Advisory > 0 {
			line += fmt.Sprintf(", %d advisory (decides nothing)", st.Advisory)
		}
		if st.Failed > 0 {
			line += fmt.Sprintf(", %d failed", st.Failed)
		}
		if st.Unknown > 0 {
			line += fmt.Sprintf(", %d unknown (a status or outcome this kiln does not know)", st.Unknown)
		}
		line += fmt.Sprintf("; the gate failed in %d", st.GateFailed)
		if st.GateInconclusive > 0 {
			line += fmt.Sprintf(", was inconclusive in %d", st.GateInconclusive)
		}
		io.printf("%s\n", line)
	}
}

// plural is "s" unless n is one.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
