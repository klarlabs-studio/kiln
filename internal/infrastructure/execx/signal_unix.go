//go:build unix

package execx

import (
	"os/exec"
	"syscall"
)

// signalOf is the signal that ended the process, or 0.
func signalOf(ee *exec.ExitError) int {
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return int(ws.Signal())
	}
	return 0
}

// signalName is the signal's name as the system gives it ("killed").
func signalName(sig int) string { return syscall.Signal(sig).String() }
