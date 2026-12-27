package envconfig

import "fmt"

// VarRerunRed is #412's setting: whether a box holds an automatic rerun of
// a red pull request head until no other build waits for the machine. A box
// setting, the owner's per box; unset keeps today's behaviour.
const VarRerunRed = "KILN_RERUN_RED"

// RerunRedWhenIdle reports that this box holds red reruns for an idle
// machine.
func (e Env) RerunRedWhenIdle() bool { return e.RerunRed == "idle" }

func (e Env) validateRerunRed() error {
	switch e.RerunRed {
	case "", "idle":
		return nil
	}
	return fmt.Errorf("%s=%q: want %q, or unset for a rerun at once", VarRerunRed, e.RerunRed, "idle")
}
