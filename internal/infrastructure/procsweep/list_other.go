//go:build !darwin

package procsweep

import (
	"errors"
	"time"
)

// listProcs is never reached off macOS: available refuses first.
func listProcs() ([]Proc, error) {
	return nil, errors.New("procsweep: no process listing on this platform")
}

// bootTime is never reached off macOS either.
func bootTime() (time.Time, error) {
	return time.Time{}, errors.New("procsweep: no boot time on this platform")
}
