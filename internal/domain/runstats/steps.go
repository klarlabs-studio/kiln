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
	// Runs are the attempts with steps recorded; FailedRuns those whose
	// gate failed. A failing gate's timings are kept: they show where the
	// time went before it failed.
	Runs, FailedRuns int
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
	// it, an earlier step having failed. FailedRuns are the runs listing it
	// whose gate failed.
	Runs, Executed, NotExecuted, NotReached, FailedRuns int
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
		failed := r.Phase == run.PhaseFailed
		s.Runs++
		if failed {
			s.FailedRuns++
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
			if failed {
				stat.FailedRuns++
			}
			switch {
			case st.Status == "not_run":
				stat.NotReached++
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
