//go:build unix

package loadavg

import (
	"runtime"
	"syscall"
	"time"
)

// Children reads the CPU time of this process's finished children
// (ports.GateCPU). A child's own reaped descendants are included, so once a
// gate has exited it covers the gate's whole process tree, except detached
// daemons nobody waited for.
type Children struct{}

// ChildrenCPU is the user and system time of every child this process has
// waited for.
func (Children) ChildrenCPU() (time.Duration, error) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &ru); err != nil {
		return 0, err
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano()), nil
}

// CPUs is the machine's CPU count.
func (Children) CPUs() int { return runtime.NumCPU() }
