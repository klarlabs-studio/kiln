//go:build !darwin && !linux

package loadavg

import (
	"errors"
	"runtime"
)

// errUnsupported reports a platform kiln cannot read the load on. The engine
// treats an unreadable load as no reading, so a gate failure there stays the
// commit's.
var errUnsupported = errors.New("loadavg: not supported on " + runtime.GOOS)

func oneMinute() (float64, error) { return 0, errUnsupported }
