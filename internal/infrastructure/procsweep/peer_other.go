//go:build !darwin

package procsweep

import (
	"context"
	"errors"
)

// socketPeer is only asked on macOS, the one platform that sweeps.
func socketPeer(context.Context, string) (int, error) {
	return 0, errors.New("procsweep: a socket's peer is read on macOS only")
}
