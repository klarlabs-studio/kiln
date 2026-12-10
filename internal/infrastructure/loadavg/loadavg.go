// Package loadavg reads the machine's load for the engine's oversubscription
// check (ports.MachineLoad).
package loadavg

import (
	"fmt"
	"runtime"
)

// System reads this machine's one-minute load average per CPU.
type System struct{}

// PerCore returns the one-minute load average divided by the CPU count.
func (System) PerCore() (float64, error) {
	one, err := oneMinute()
	if err != nil {
		return 0, err
	}
	return perCore(one, runtime.NumCPU())
}

func perCore(one float64, cpus int) (float64, error) {
	if cpus < 1 {
		return 0, fmt.Errorf("loadavg: %d CPUs", cpus)
	}
	if one < 0 {
		return 0, fmt.Errorf("loadavg: negative load %v", one)
	}
	return one / float64(cpus), nil
}
