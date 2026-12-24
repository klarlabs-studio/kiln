package lock

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// publishLockName is the publish lock's file in the slot directory: beside
// the slots, so every box that shares them shares it too.
const publishLockName = "publish"

// PublishLock is the boxes' publish lock (ports.PublishLock): a flock on a
// file beside their build slots.
type PublishLock struct{ path string }

// NewPublishLock is the publish lock of the boxes whose slots are in
// slotDir.
func NewPublishLock(slotDir string) *PublishLock {
	return &PublishLock{path: filepath.Join(slotDir, publishLockName)}
}

// TryTake takes the lock for holder, or fails with ports.ErrPublishRunning,
// naming who holds it.
func (p *PublishLock) TryTake(holder string) (ports.BuildSlot, error) {
	l, err := TryAcquire(p.path, holder)
	switch {
	case errors.Is(err, ErrBusy):
		return nil, fmt.Errorf("%w (held by %s)", ports.ErrPublishRunning, ReadHolder(p.path))
	case err != nil:
		return nil, fmt.Errorf("publish lock: %w", err)
	}
	return l, nil
}

// Take waits for the lock until ctx ends, looking every poll; wait, when
// not nil, is told once who it waits for.
func (p *PublishLock) Take(ctx context.Context, holder string, poll time.Duration, wait func(error)) (ports.BuildSlot, error) {
	for told := false; ; {
		l, err := p.TryTake(holder)
		if !errors.Is(err, ports.ErrPublishRunning) {
			return l, err
		}
		if !told && wait != nil {
			wait(err)
		}
		told = true
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
}
