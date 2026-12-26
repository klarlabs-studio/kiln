// Package runstats summarises a ledger: how long a commit takes from the
// moment a box found it eligible to its result, how many results the machine
// verifies per hour, and what each costs in runner time (#192, #190 step 1).
//
// It is read-only arithmetic over run records. Attempts of one commit of one
// ref are deduplicated into one result, its latest finished attempt's; a
// result counts in the window its last attempt finished in.
package runstats

import (
	"math"
	"slices"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// Outcome classes one attempt.
type Outcome string

const (
	// Passed is a gate that ran and passed.
	Passed Outcome = "passed"
	// Reused is a result that stood on the commit's own existing note.
	Reused Outcome = "reused_note"
	// ReusedTree is a result that stood on the proof of another commit with
	// an identical tree (tree-keyed reuse, #191).
	ReusedTree Outcome = "reused_tree"
	// Republished is a proof the gate made earlier, published without a
	// gate after its publication failed (#188).
	Republished Outcome = "republished"
	// Failed is a commit its gate or a task rejected.
	Failed Outcome = "failed"
	// Inconclusive is a gate on an oversubscribed machine.
	Inconclusive Outcome = "inconclusive"
	// PublishFailed is a passing gate whose note did not reach the remote.
	PublishFailed Outcome = "publish_failed"
	// Superseded is a run cancelled because its head moved on.
	Superseded Outcome = "superseded"
	// Environment is any other failure of the box's.
	Environment Outcome = "environment"
)

// OutcomeOf classes a finished attempt.
func OutcomeOf(r *run.Run) Outcome {
	if r.Phase == run.PhaseSucceeded {
		switch {
		case r.Republished:
			return Republished
		case r.ProvenBy != "":
			return ReusedTree
		case r.Skipped:
			return Reused
		}
		return Passed
	}
	switch r.Cause {
	case run.CauseCommit:
		return Failed
	case run.CauseProvenance:
		return PublishFailed
	case run.CauseSuperseded:
		return Superseded
	}
	if r.Load != nil {
		return Inconclusive
	}
	return Environment
}

// Verified reports whether an outcome is a result the commit can stand on.
func (o Outcome) Verified() bool {
	return o == Passed || o == Reused || o == ReusedTree || o == Republished
}

// Summary is a window's numbers.
type Summary struct {
	From, To time.Time
	// Results are the deduplicated results whose last attempt finished in
	// the window; Verified those that passed or were reused.
	Results, Verified int
	// Superseded are the commits whose last attempt in the window was
	// cancelled because their head moved on. They are no result: nobody
	// waits for that commit's verdict. Their attempts ran all the same, so
	// they count in Attempts, Retries, the inconclusive rate and the runner
	// minutes, as the cost of the results there were.
	Superseded int
	// PerHour is verified results per hour of the window.
	PerHour float64
	// P50 and P90 are the time from discovery to a verified result,
	// nearest rank.
	P50, P90 time.Duration
	// RunnerMinutesPerResult is every attempt's run time, over the results.
	RunnerMinutesPerResult float64
	// Attempts are the runs behind the results and the superseded commits;
	// Retries those beyond each one's first.
	Attempts, Retries int
	// InconclusiveRate is the share of attempts that were inconclusive.
	InconclusiveRate float64
	// ByOutcome counts results by their outcome.
	ByOutcome map[Outcome]int
	// Triggers counts the attempts behind the results and the superseded
	// commits by why each ran (run.Trigger); "unrecorded" for attempts from
	// before triggers were recorded (#192).
	Triggers map[string]int
	// Memory and UntrustedMemory are the gate's peak memory over the
	// attempts that finished in the window, trusted runs and runs without
	// secrets apart (#192); MemoryUnknown counts the attempts whose gate ran
	// without a figure (an older kiln, a platform that reports none).
	Memory, UntrustedMemory MemoryStat
	MemoryUnknown           int
	// GateStatusLooked counts the attempts finished in the window whose
	// gate passed in a repository that turns warden's commit status on, so
	// kiln looked for it (#343); GateStatus counts them by what the forge
	// showed. Missing, pending and unknown stay apart: warden ADR 0015 asks
	// how often the status is missing, and a read that failed says nothing
	// about that.
	GateStatusLooked int
	GateStatus       map[run.GateStatus]int
	// SameTree is ADR 0021's dry count over the runs started in the window.
	SameTree SameTreeStat
}

// SameTreeStat sums ADR 0021's dry count: the trusted pushes it counted,
// how many would have reused their same-tree parent's proof and the gate
// time that would have saved, and what stopped the others, by condition.
type SameTreeStat struct {
	Counted, Would int
	WouldGate      time.Duration
	StoppedBy      map[int]int
}

func sameTreeOf(runs []*run.Run, from, to time.Time) SameTreeStat {
	st := SameTreeStat{StoppedBy: map[int]int{}}
	for _, r := range runs {
		if r.SameTree == nil || r.StartedAt.Before(from) || !r.StartedAt.Before(to) {
			continue
		}
		st.Counted++
		if !r.SameTree.Would {
			st.StoppedBy[r.SameTree.StoppedBy]++
			continue
		}
		st.Would++
		if r.Timing != nil {
			if d, err := time.ParseDuration(r.Timing.Gate); err == nil && d > 0 {
				st.WouldGate += d
			}
		}
	}
	return st
}

// MemoryStat is the gate's peak resident memory over some runs (#192): the
// largest process of each gate, as the kernel accounted it, in bytes. P50
// and P90 are nearest rank.
type MemoryStat struct {
	Runs          int
	P50, P90, Max int64
}

type key struct{ repo, ref, sha string }

// Summarize computes the window [from, to).
func Summarize(runs []*run.Run, from, to time.Time) Summary {
	s := Summary{From: from, To: to, ByOutcome: map[Outcome]int{}, Triggers: map[string]int{},
		SameTree: sameTreeOf(runs, from, to)}
	groups := map[key][]*run.Run{}
	for _, r := range runs {
		if r == nil || r.FinishedAt.IsZero() || (r.Phase != run.PhaseSucceeded && r.Phase != run.PhaseFailed) {
			continue
		}
		k := key{r.Repo, r.Ref, r.SHA}
		groups[k] = append(groups[k], r)
	}
	var toResult []time.Duration
	var runner time.Duration
	inconclusive := 0
	for _, attempts := range groups {
		slices.SortFunc(attempts, func(a, b *run.Run) int { return a.FinishedAt.Compare(b.FinishedAt) })
		last := attempts[len(attempts)-1]
		if last.FinishedAt.Before(from) || !last.FinishedAt.Before(to) {
			continue
		}
		outcome := OutcomeOf(last)
		if outcome == Superseded {
			s.Superseded++
		} else {
			s.Results++
			s.ByOutcome[outcome]++
		}
		s.Attempts += len(attempts)
		s.Retries += len(attempts) - 1
		for _, a := range attempts {
			runner += a.FinishedAt.Sub(a.StartedAt)
			if OutcomeOf(a) == Inconclusive {
				inconclusive++
			}
			trigger := string(a.Trigger)
			if trigger == "" {
				trigger = "unrecorded"
			}
			s.Triggers[trigger]++
		}
		if outcome.Verified() {
			s.Verified++
			toResult = append(toResult, last.FinishedAt.Sub(firstSeen(attempts)))
		}
	}
	if hours := to.Sub(from).Hours(); hours > 0 {
		s.PerHour = float64(s.Verified) / hours
	}
	if s.Results > 0 {
		s.RunnerMinutesPerResult = runner.Minutes() / float64(s.Results)
	}
	if s.Attempts > 0 {
		s.InconclusiveRate = float64(inconclusive) / float64(s.Attempts)
	}
	s.P50, s.P90 = percentile(toResult, 0.5), percentile(toResult, 0.9)
	s.Memory, s.UntrustedMemory, s.MemoryUnknown = summarizeMemory(runs, from, to)
	s.GateStatusLooked, s.GateStatus = summarizeGateStatus(runs, from, to)
	return s
}

// summarizeGateStatus counts, over the attempts that finished in [from,
// to), what the forge showed for the status of a gate kiln looked at
// (#343).
func summarizeGateStatus(runs []*run.Run, from, to time.Time) (int, map[run.GateStatus]int) {
	looked, by := 0, map[run.GateStatus]int{}
	for _, r := range runs {
		if r == nil || r.GateStatus == "" || r.FinishedAt.Before(from) || !r.FinishedAt.Before(to) {
			continue
		}
		looked++
		by[r.GateStatus]++
	}
	return looked, by
}

// firstSeen is when the commit's first attempt was discovered eligible: the
// recorded discovery, or, on a ledger without it, its start less its queue.
func firstSeen(attempts []*run.Run) time.Time {
	var first time.Time
	for _, a := range attempts {
		t := a.StartedAt
		if a.Timing != nil {
			if d, err := time.Parse(time.RFC3339, a.Timing.Discovered); err == nil {
				t = d
			} else if q, err := time.ParseDuration(a.Timing.Queue); err == nil {
				t = t.Add(-q)
			}
		}
		if first.IsZero() || t.Before(first) {
			first = t
		}
	}
	return first
}

// percentile is the nearest-rank percentile p of ds, zero for none.
func percentile(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	sorted := slices.Clone(ds)
	slices.Sort(sorted)
	i := max(int(math.Ceil(p*float64(len(sorted))))-1, 0)
	return sorted[i]
}

// summarizeMemory is the gate's peak memory over the attempts that finished
// in [from, to) with a gate that ran (#192).
func summarizeMemory(runs []*run.Run, from, to time.Time) (trusted, untrusted MemoryStat, unknown int) {
	var t, u []int64
	for _, r := range runs {
		if r == nil || r.Timing == nil || r.Timing.Warden == "" || r.FinishedAt.Before(from) || !r.FinishedAt.Before(to) {
			continue
		}
		switch {
		case r.Timing.PeakRSS <= 0:
			unknown++
		case r.Timing.PeakRSSUntrusted:
			u = append(u, r.Timing.PeakRSS)
		default:
			t = append(t, r.Timing.PeakRSS)
		}
	}
	return memoryStat(t), memoryStat(u), unknown
}

func memoryStat(peaks []int64) MemoryStat {
	if len(peaks) == 0 {
		return MemoryStat{}
	}
	sorted := slices.Clone(peaks)
	slices.Sort(sorted)
	rank := func(p float64) int64 { return sorted[max(int(math.Ceil(p*float64(len(sorted))))-1, 0)] }
	return MemoryStat{Runs: len(sorted), P50: rank(0.5), P90: rank(0.9), Max: sorted[len(sorted)-1]}
}
