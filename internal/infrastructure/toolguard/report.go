package toolguard

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// Observation is how far a record's run was observed (#179).
type Observation string

const (
	// ObservedToTheEnd: the guard compared at the run's end.
	ObservedToTheEnd Observation = "observed to the run's end"
	// EndNotCompared: the run ended, but the comparison at its end failed;
	// the record says why.
	EndNotCompared Observation = "the run ended, but its end could not be compared"
	// NeverObserved: the record names its run, and nothing was recorded at
	// its end: kiln was stopped (killed, crashed) before it compared, or the
	// run is still going.
	NeverObserved Observation = "never observed to the run's end"
	// Legacy: a record taken before records named their run, with no end
	// recorded. Which run took it, and how it ended, are unknown.
	Legacy Observation = "a legacy record: which run took it, and how it ended, are unknown"
	// BaselineAccepted: the operator accepted the files as they were
	// (kiln box ack-tools re-took a fork's record); no run was observed.
	// The record says when, and which run's record it replaced.
	BaselineAccepted Observation = "a baseline the operator accepted, not a run observed"
	// LooksAccepted: no run, and a finish equal to its start, as kiln box
	// ack-tools wrote a baseline before acknowledgements were recorded. The
	// record does not say so itself.
	LooksAccepted Observation = "looks like a baseline the operator accepted"
)

// Backing is whether the file a refused path ran when it was recorded is
// still there as recorded: a fact about that file, never about who changed
// the path.
type Backing string

const (
	// BackingNone: the path was not there when the record was taken.
	BackingNone Backing = ""
	// BackingMatches: the recorded file is still there, the same file
	// (device, inode, size, mtime and ctime) as recorded.
	BackingMatches Backing = "still as recorded"
	// BackingChanged: a file is at the recorded name, but not the one
	// recorded, or not as it was.
	BackingChanged Backing = "not as recorded"
	// BackingGone: nothing is at the recorded name.
	BackingGone Backing = "gone"
	// BackingUnknown: the record does not pin the file (no inode or change
	// time, as on platforms without them and in older records), or it named
	// no file the path ran.
	BackingUnknown Backing = "unknown: the record does not pin that file"
)

// RefusedPath is one path a record refuses.
type RefusedPath struct {
	Path string
	// New is a path that was not there when the record was taken.
	New bool
	// At is the kernel's last change time of what is there now, and When
	// places it against the run (during it, after it, or unknown).
	At   time.Time
	When string
	// Recorded is the file the path ran when it was recorded; Now is the
	// file it runs now. Either is empty when there is none.
	Recorded, Now string
	// Backing is whether Recorded is still there as it was recorded.
	Backing Backing
}

// Report is one record of the tool guard, read without changing anything
// (#179): which run took it, how far that run was observed, the paths it
// refuses, and apart from those the vendor updates and relinks it lets
// through.
type Report struct {
	Record            string
	Repo              string
	RunID             string
	Lasting           bool
	Started, Finished time.Time
	Outcome           ports.RunOutcome
	// Acknowledged and ReplacedRun are set for a baseline the operator
	// accepted: when, and the run whose record it replaced.
	Acknowledged time.Time
	ReplacedRun  string
	Observation  Observation
	// Note says more about the observation: why an end could not be
	// compared, or what a missing one can mean.
	Note    string
	Refused []RefusedPath
	// Updates are paths a vendor update replaced that the guard would
	// accept, and Relinks links re-created pointing at the same file. The
	// report records neither: a trusted run's check does.
	Updates, Relinks []string
}

// Report reads the records of one box (repoDir) or of every box (empty), for
// the operator deciding what to do about a refusal. It writes nothing: a
// vendor update it would accept is listed, not recorded, and no record is
// acknowledged, taken again or removed. It says what changed and when, and
// never who changed it.
func (g *Guard) Report(ctx context.Context, repoDir string) ([]Report, error) {
	want := ""
	if repoDir != "" {
		abs, err := filepath.Abs(repoDir)
		if err != nil {
			return nil, fmt.Errorf("toolguard: %w", err)
		}
		want = abs
	}
	paths, err := g.records()
	if err != nil {
		return nil, err
	}
	var out []Report
	for _, path := range paths {
		rec, err := load(path)
		if err != nil {
			return out, err
		}
		if want != "" && rec.Repo != want {
			continue
		}
		d, err := rec.changed(ctx, g)
		if err != nil {
			return out, err
		}
		obs, note := rec.observation()
		r := Report{
			Record: path, Repo: rec.Repo, RunID: rec.RunID, Lasting: rec.Lasting,
			Started: rec.Started, Finished: rec.Finished, Outcome: rec.Outcome,
			Acknowledged: rec.Acknowledged, ReplacedRun: rec.ReplacedRun,
			Observation: obs, Note: note, Relinks: d.relinks,
		}
		for _, c := range d.changes {
			r.Refused = append(r.Refused, rec.refusedPath(c))
		}
		for _, u := range d.updates {
			r.Updates = append(r.Updates, u.path)
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Report) int { return strings.Compare(a.Record, b.Record) })
	return out, nil
}

// observation is how far the record's run was observed, and a note on it.
func (r record) observation() (Observation, string) {
	switch {
	case !r.Acknowledged.IsZero():
		return BaselineAccepted, "accepted by the operator at " + r.Acknowledged.UTC().Format(time.RFC3339) +
			" with kiln box ack-tools, " + r.replacing()
	case r.looksAccepted():
		return LooksAccepted, "it names no run and its finish equals its start, as kiln box ack-tools wrote " +
			"a baseline before acknowledgements were recorded (#179); the record does not say so itself"
	case !r.Finished.IsZero() && r.RunID == "":
		return ObservedToTheEnd, "compared at " + r.Finished.UTC().Format(time.RFC3339) +
			"; which run took it is not recorded (a record from before #179)"
	case !r.Finished.IsZero():
		return ObservedToTheEnd, "compared at " + r.Finished.UTC().Format(time.RFC3339)
	case r.Unobserved != "":
		return EndNotCompared, r.Unobserved
	case r.RunID == "":
		return Legacy, "taken before kiln recorded which run a record is for (#179), with no end recorded"
	default:
		return NeverObserved, "nothing was recorded at the run's end: kiln was stopped before it compared " +
			"(killed, crashed, or the machine restarted), or the run is still going"
	}
}

// refusedPath describes one refused path against the record.
func (r record) refusedPath(c change) RefusedPath {
	p := RefusedPath{Path: c.path, At: c.at, When: r.when(c.at)}
	if now, ok, err := fingerprintOf(c.path); err == nil && ok {
		p.Now = now.runs(c.path)
	}
	was, known := r.Files[c.path]
	if !known {
		p.New = true
		return p
	}
	p.Recorded = was.runs(c.path)
	p.Backing = backingOf(was, p.Recorded)
	return p
}

// backingOf is whether file, the file a path ran when was was recorded, is
// still that file as it was.
func backingOf(was fingerprint, file string) Backing {
	if file == "" {
		return BackingUnknown
	}
	pinned := was.Self
	if was.Self.isLink() {
		pinned = was.Target
	}
	if !identifies(pinned) {
		return BackingUnknown
	}
	st, ok, err := lstat(file)
	switch {
	case err != nil:
		return BackingUnknown
	case !ok:
		return BackingGone
	case st == pinned:
		return BackingMatches
	default:
		return BackingChanged
	}
}
