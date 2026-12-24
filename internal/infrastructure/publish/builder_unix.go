//go:build unix

package publish

import (
	"errors"
	"syscall"
)

// pidAlive: signal 0 reaches a running process; EPERM means it runs as
// another user, which is alive too.
func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
