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
	steps []string
	exit  *execx.ExitError
}

func (g *gateFailure) Error() string {
	summary := g.exit.Summary()
	switch n := len(g.steps); {
	case n == 0:
		return summary + "; the gate's output is in the box log"
	case n == 1:
		return fmt.Sprintf("step %s failed (%s)", g.steps[0], summary)
	case n > maxFailedSteps:
		return fmt.Sprintf("steps %s and %d more failed (%s)",
			strings.Join(g.steps[:maxFailedSteps], ", "), n-maxFailedSteps, summary)
	default:
		return fmt.Sprintf("steps %s failed (%s)", strings.Join(g.steps, ", "), summary)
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
			if s.Status == "fail" || s.Status == "error" {
				g.steps = append(g.steps, s.Step)
			}
		}
	}
	return g
}
