package runstats

import (
	"cmp"
	"slices"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// StepSummary is warden's per-step timing over a window (#192): every
// attempt that finished in it with steps recorded, trusted and untrusted
// runs apart (a fork's gate can report any figures it likes, #192 review).
type StepSummary struct {
	From, To time.Time
	// Untrusted says which runs this summary covers.
	Untrusted bool
	// Runs are the attempts with steps recorded. GateFailed are those whose
	// gate failed, by the gate's own verdict, not the run's phase: a gate
	// that passed before a failed build is no failed gate (#331 review).
	// GateInconclusive are those whose gate reached no verdict (a held lock,
	// a missing tool, a cancelled or timed-out run), counted in neither.
	// A failing gate's timings are kept: they show where the time went.
	Runs, GateFailed, GateInconclusive int
	// BatchShare is the batches' time over the Warden phase kiln timed,
	// over the same runs: what is left is warden's own work between them
	// and the scanner after it.
	BatchShare float64
	// Steps are the slowest first, by p90; ties in the order they first
	// appear.
	Steps []StepStat
}

// StepStat is one step over a StepSummary's runs.
type StepStat struct {
	Step string
	// Runs listed the step; Executed ran it; NotExecuted passed it without
	// doing its work (cached, predicted, skipped); NotReached never got to
	// it, an earlier step having failed; Advisory ran it as an advisory
	// step, whose result decides nothing (#358). GateFailed and
	// GateInconclusive are the runs listing it whose gate failed, or
	// reached no verdict.
	Runs, Executed, NotExecuted, NotReached, Advisory, GateFailed, GateInconclusive int
	// Failed failed, errored or timed out (warden ADR 0019); Unknown had a
	// status or outcome kiln did not know, never counted as executed or
	// skipped.
	Failed, Unknown int
	// P50 and P90 are over the step's measured durations, nearest rank.
	P50, P90 time.Duration
}

// SummarizeSteps computes the step statistics of the runs, trusted or
// untrusted as asked, that finished in [from, to).
func SummarizeSteps(runs []*run.Run, from, to time.Time, untrusted bool) StepSummary {
	s := StepSummary{From: from, To: to, Untrusted: untrusted}
	byName := map[string]*StepStat{}
	durations := map[string][]time.Duration{}
	var order []string
	var batches, warden time.Duration
	for _, r := range runs {
		if r == nil || r.Timing == nil || len(r.Timing.Steps) == 0 || r.Timing.StepsUntrusted != untrusted ||
			r.FinishedAt.Before(from) || !r.FinishedAt.Before(to) {
			continue
		}
		gate := r.Timing.StepsGate
		s.Runs++
		switch gate {
		case "failed":
			s.GateFailed++
		case "inconclusive":
			s.GateInconclusive++
		}
		if phase, err := time.ParseDuration(r.Timing.Warden); err == nil && phase > 0 {
			warden += phase
			for _, b := range r.Timing.Batches {
				batches += time.Duration(b.DurationMS) * time.Millisecond
			}
		}
		for _, st := range r.Timing.Steps {
			stat := byName[st.Step]
			if stat == nil {
				stat = &StepStat{Step: st.Step}
				byName[st.Step] = stat
				order = append(order, st.Step)
			}
			stat.Runs++
			switch gate {
			case "failed":
				stat.GateFailed++
			case "inconclusive":
				stat.GateInconclusive++
			}
			switch st.Status {
			case "fail", "error", "timed_out":
				stat.Failed++
			}
			// "" is how a record from before warden ADR 0019 kept a word
			// kiln did not know (#358).
			// An unknown step counts only as unknown (and as failed, when its
			// status says so): never as executed, skipped, advisory or not
			// reached.
			switch {
			case st.Status == run.StepUnknown || st.Status == "" || st.Outcome == run.StepUnknown:
				stat.Unknown++
			case st.Status == "not_run":
				stat.NotReached++
			case st.Outcome == "advisory":
				stat.Advisory++
			case st.Outcome == "executed":
				stat.Executed++
			case st.Outcome != "":
				stat.NotExecuted++
			}
			if st.DurationMS != nil {
				durations[st.Step] = append(durations[st.Step], time.Duration(*st.DurationMS)*time.Millisecond)
			}
		}
	}
	if warden > 0 {
		s.BatchShare = float64(batches) / float64(warden)
	}
	for _, name := range order {
		stat := byName[name]
		stat.P50, stat.P90 = percentile(durations[name], 0.5), percentile(durations[name], 0.9)
		s.Steps = append(s.Steps, *stat)
	}
	slices.SortStableFunc(s.Steps, func(a, b StepStat) int { return cmp.Compare(b.P90, a.P90) })
	return s
}
