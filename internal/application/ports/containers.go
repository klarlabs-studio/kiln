package ports

import (
	"context"
	"errors"
)

// ErrContainerRunning reports a container that runs, or that the engine
// can restart, and can write what a trusted run reads: the box's clone, the
// user's git configuration, a directory on PATH or kiln's own records, by a
// writable mount, a bind-backed volume, the engine's socket, or a privileged
// or host-pid run (#262). A run without secrets can start one detached on
// the box's docker engine, where no process sweep sees it. It also reports
// an engine kiln cannot read.
var ErrContainerRunning = errors.New("a container on the box's docker engine can reach what a trusted run reads")

// ContainerGuard keeps a trusted run from starting beside a container that
// can write a path the box's guards watch (#262).
type ContainerGuard interface {
	// Clean refuses, with ErrContainerRunning, while such a container runs
	// for the box at repoDir.
	Clean(ctx context.Context, repoDir string) error
}

// PublishBuilders removes what publishes left on the docker engine: their
// builders, containers and state volumes. It does not ask whether a publish
// still runs: only the publish lock's holder may call it.
type PublishBuilders interface {
	RemoveAll(ctx context.Context) error
}
