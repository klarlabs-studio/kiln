//go:build !unix

package loadavg

import (
	"errors"
	"runtime"
	"time"
)

// Children gives no reading here, so no gate is ever judged to load the
// machine by itself: its inconclusive runs keep being retried.
type Children struct{}

// ChildrenCPU reports that it cannot read.
func (Children) ChildrenCPU() (time.Duration, error) {
	return 0, errors.New("loadavg: child CPU time not supported on " + runtime.GOOS)
}

// CPUs is the machine's CPU count.
func (Children) CPUs() int { return runtime.NumCPU() }
