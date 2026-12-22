//go:build !unix

package execx

import (
	"os/exec"
	"strconv"
)

// signalOf is 0 where processes are not ended by signals.
func signalOf(*exec.ExitError) int { return 0 }

func signalName(sig int) string { return "signal " + strconv.Itoa(sig) }
