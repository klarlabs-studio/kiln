//go:build unix

package loadavg

import (
	"os/exec"
	"testing"
)

// The reading grows by what a finished child used, so the engine can take
// the difference across a gate.
func TestChildrenCPUCountsAFinishedChild(t *testing.T) {
	before, err := Children{}.ChildrenCPU()
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("sh", "-c", "i=0; while [ $i -lt 200000 ]; do i=$((i+1)); done").Run(); err != nil {
		t.Skipf("no shell to burn CPU with: %v", err)
	}
	after, err := Children{}.ChildrenCPU()
	if err != nil {
		t.Fatal(err)
	}
	if after <= before {
		t.Errorf("children CPU did not grow: before %s, after %s", before, after)
	}
	if (Children{}).CPUs() < 1 {
		t.Error("no CPUs")
	}
}
