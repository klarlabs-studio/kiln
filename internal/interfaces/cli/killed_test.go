package cli

import (
	"errors"
	"fmt"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// A killed warden is a machine problem, not a rejected change (#332): kiln
// run exits in the machine bucket (3), never the failed-gate one.
func TestAKilledWardenExitsAsAMachineProblem(t *testing.T) {
	err := classify(fmt.Errorf("%w: warden: killed by signal 9 (killed)", ports.ErrGateKilled))
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != ExitConfig {
		t.Errorf("classify = %v, want exit %d (a machine problem)", err, ExitConfig)
	}
}
