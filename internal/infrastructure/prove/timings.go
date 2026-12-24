package prove

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// The limits on a warden.timings/v1 document (#192). The gate writes it,
// and on a box that runs as the operator a step of the gate can write it
// too, so kiln reads it as hostile input: anything it cannot check is
// dropped whole.
const (
	timingsSchema   = "warden.timings/v1"
	maxTimingsBytes = 256 << 10
	maxTimingsSteps = 200
	// timingsSlack is how far past the Warden phase kiln timed a claimed
	// duration may go: warden's clock starts a little after kiln's.
	timingsSlack = time.Second
)

// plainStepName is a step name kiln records as it is. Any other is
// recorded by its place (step-<n>), so no text of the gate's reaches the
// ledger, the log or a status.
var plainStepName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

var (
	// advisory is a step warden ran as advisory (warden 0.51.0, its ADR
	// 0017, #358): shown, never a pass or a failure. timed_out is a step
	// warden stopped at its timeout (its ADR 0019): a failure.
	stepStatuses = map[string]bool{"pass": true, "fail": true, "needs_approval": true, "not_run": true, "error": true,
		"advisory": true, "timed_out": true}
	stepOutcomes = map[string]bool{"": true, "executed": true, "cached": true, "predicted": true, "skipped": true, "advisory": true}
)

// timingsRead is what kiln took from the document: its steps and batches,
// or why it took nothing. Dropped is kiln's own words, never the
// document's.
type timingsRead struct {
	Steps   []run.StepTiming
	Batches []run.BatchTiming
	Dropped string
}

type timingsDoc struct {
	Schema  string `json:"schema"`
	Timings *struct {
		Batches []struct {
			Index      int   `json:"index"`
			Parallel   bool  `json:"parallel"`
			DurationMS int64 `json:"duration_ms"`
		} `json:"batches"`
		Steps []struct {
			Step       string `json:"step"`
			Batch      int    `json:"batch"`
			Status     string `json:"status"`
			Outcome    string `json:"outcome"`
			DurationMS *int64 `json:"duration_ms"`
		} `json:"steps"`
	} `json:"timings"`
}

// readTimings reads the document warden wrote at path, for a Warden phase
// kiln measured as phase. It never fails the run: a document it cannot
// trust is dropped, and the run's result is what the gate said.
func readTimings(path string, phase time.Duration) timingsRead {
	f, err := openTimings(path)
	if err != nil {
		return timingsRead{Dropped: err.Error()}
	}
	defer func() { _ = f.Close() }()
	body, err := io.ReadAll(io.LimitReader(f, maxTimingsBytes+1))
	if err != nil {
		return timingsRead{Dropped: "the timings file could not be read"}
	}
	if len(body) > maxTimingsBytes {
		return timingsRead{Dropped: fmt.Sprintf("the timings file is larger than %d bytes", maxTimingsBytes)}
	}
	return parseTimings(body, phase)
}

func parseTimings(body []byte, phase time.Duration) timingsRead {
	var d timingsDoc
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&d); err != nil {
		return timingsRead{Dropped: "the timings file is not a JSON document"}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return timingsRead{Dropped: "the timings file holds more than one document"}
	}
	switch {
	case d.Schema != timingsSchema:
		return timingsRead{Dropped: "the timings file is not " + timingsSchema}
	case d.Timings == nil:
		return timingsRead{Dropped: "the timings file has no timings"}
	case len(d.Timings.Steps) > maxTimingsSteps || len(d.Timings.Batches) > maxTimingsSteps:
		return timingsRead{Dropped: fmt.Sprintf("the timings file lists more than %d steps or batches", maxTimingsSteps)}
	}
	bound := (phase + timingsSlack).Milliseconds()
	out := timingsRead{}
	seen := map[string]bool{}
	var batches int64
	for _, b := range d.Timings.Batches {
		if b.DurationMS < 0 || b.DurationMS > bound {
			return timingsRead{Dropped: "a batch's duration is outside the Warden phase kiln measured"}
		}
		// Batches run one after another: together they fit in the phase
		// too, whatever each claims (#192 review).
		if batches += b.DurationMS; batches > bound {
			return timingsRead{Dropped: "the batches together take longer than the Warden phase kiln measured"}
		}
		out.Batches = append(out.Batches, run.BatchTiming{Index: b.Index, Parallel: b.Parallel, DurationMS: b.DurationMS})
	}
	for i, s := range d.Timings.Steps {
		// A word kiln does not know, a later warden's, is kept as unknown,
		// that word alone: the step's other word, its time and the other
		// steps are still checked and kept, and no text of the document's
		// is (#358, warden ADR 0019).
		status, outcome := s.Status, s.Outcome
		if !stepStatuses[status] {
			status = run.StepUnknown
		}
		if !stepOutcomes[outcome] {
			outcome = run.StepUnknown
		}
		if s.DurationMS != nil && (*s.DurationMS < 0 || *s.DurationMS > bound) {
			return timingsRead{Dropped: "a step's duration is outside the Warden phase kiln measured"}
		}
		name := s.Step
		if !plainStepName.MatchString(name) {
			name = fmt.Sprintf("step-%d", i+1)
		}
		// warden collapses duplicate steps, so it never names one twice; a
		// document that does, or whose renamed step takes a plain step's
		// name, would count a run twice for it (#331 review).
		if seen[name] {
			return timingsRead{Dropped: "the timings file names a step twice"}
		}
		seen[name] = true
		out.Steps = append(out.Steps, run.StepTiming{
			Step: name, Batch: s.Batch, Status: status, Outcome: outcome, DurationMS: s.DurationMS,
		})
	}
	return out
}

// judgeTimingsFile says why a file is not one kiln reads timings from, or
// "": a regular file, owned by the uid the gate runs as, with one link.
func judgeTimingsFile(regular bool, uid int, nlink uint64, gateUID int) string {
	switch {
	case !regular:
		return "the timings file is not a regular file"
	case uid != gateUID:
		return "the timings file is not owned by the gate's user"
	case nlink != 1:
		return "the timings file has more than one link"
	}
	return ""
}

// errTimingsMissing is a gate that wrote no timings: an older warden, or
// a run that ended before warden could write them.
var errTimingsMissing = errors.New("warden wrote no timings file")

func missing(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return errTimingsMissing
	}
	return errors.New("the timings file could not be opened safely")
}
