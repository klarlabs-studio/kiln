package prove

import (
	"errors"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// maxFailedSteps bounds how many failed steps a reason names.
const maxFailedSteps = 5

// gateFailure is a failed gate as kiln reports it (#362): the steps
// warden's timings say failed, and the command's exit; never what warden
// printed. Its stderr carries warnings (a deprecated key, say) while the
// reason is elsewhere, and quoting it named a warning instead of a failed
// test. The step names are the timings' checked ones (plain names, or the
// step's place). The gate's whole output is in the box log, as it ran.
type gateFailure struct {
	// steps failed or errored; timedOut were stopped at their timeout
	// (warden ADR 0019).
	steps, timedOut []string
	exit            *execx.ExitError
}

func (g *gateFailure) Error() string {
	summary := g.exit.Summary()
	var parts []string
	if len(g.steps) > 0 {
		parts = append(parts, named(g.steps, "failed"))
	}
	if len(g.timedOut) > 0 {
		parts = append(parts, named(g.timedOut, "timed out"))
	}
	if len(parts) == 0 {
		return summary + "; the gate's output is in the box log"
	}
	return fmt.Sprintf("%s (%s)", strings.Join(parts, "; "), summary)
}

// named is "step a failed", "steps a, b failed" or "steps a, ... and 2
// more failed", for what the steps did.
func named(steps []string, did string) string {
	switch n := len(steps); {
	case n == 1:
		return fmt.Sprintf("step %s %s", steps[0], did)
	case n > maxFailedSteps:
		return fmt.Sprintf("steps %s and %d more %s", strings.Join(steps[:maxFailedSteps], ", "), n-maxFailedSteps, did)
	default:
		return fmt.Sprintf("steps %s %s", strings.Join(steps, ", "), did)
	}
}

// Summary is the whole reason: it holds no output (the step names are the
// timings' checked ones), so the ledger and a check may keep all of it.
func (g *gateFailure) Summary() string { return g.Error() }

// Unwrap keeps the exit reachable: its code decides retries and verdicts.
func (g *gateFailure) Unwrap() error { return g.exit }

// reported is err as a failed gate is reported: by its failed steps, when
// warden's timings name them. An error that is no command's exit is kept.
func reported(err error, phases *ports.ProvePhases) error {
	var ee *execx.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	g := &gateFailure{exit: ee}
	if phases != nil {
		for _, s := range phases.Steps {
			switch s.Status {
			case "fail", "error":
				g.steps = append(g.steps, s.Step)
			case "timed_out":
				g.timedOut = append(g.timedOut, s.Step)
			}
		}
	}
	return g
}
