//go:build !darwin

package procsweep

import "errors"

// listProcs is never reached off macOS: available refuses first.
func listProcs() ([]Proc, error) {
	return nil, errors.New("procsweep: no process listing on this platform")
}
