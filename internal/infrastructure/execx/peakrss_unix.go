//go:build unix

package execx

import (
	"os"
	"syscall"
)

// peakRSSOf is the wait's ru_maxrss in bytes (#192): the largest of the
// process and the descendants it waited for. 0 when the process never ran.
func peakRSSOf(ps *os.ProcessState) int64 {
	if ps == nil {
		return 0
	}
	ru, ok := ps.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil || ru.Maxrss <= 0 {
		return 0
	}
	return widen(ru.Maxrss) * maxrssUnit
}

// widen is a platform's rusage field as an int64: Maxrss is int32 on some
// platforms and int64 on others.
func widen[T ~int32 | ~int64](v T) int64 { return int64(v) }
