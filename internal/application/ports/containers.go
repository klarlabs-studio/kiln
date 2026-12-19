package ports

import (
	"context"
	"errors"
)

// ErrContainerRunning reports a running container that can write what a
// trusted run reads: the box's clone, the user's git configuration, a
// directory on PATH or kiln's own records (#262). A run without secrets can
// start one detached on the box's docker engine, where no process sweep
// sees it.
var ErrContainerRunning = errors.New("a running container can write what a trusted run reads")

// ContainerGuard keeps a trusted run from starting beside a container that
// mounts, writable, a path the box's guards watch (#262).
type ContainerGuard interface {
	// Clean refuses, with ErrContainerRunning, while such a container runs
	// for the box at repoDir.
	Clean(ctx context.Context, repoDir string) error
}
