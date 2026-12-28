package lock

import (
	"errors"
	"fmt"
	"path/filepath"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// toolsRerunName is the file of the boxes' tools-rerun turn, beside their
// build slots: every box that shares the slots shares it too.
const toolsRerunName = "tools-rerun"

// Turn is a flock beside the build slots that one holder at a time takes,
// across every box that shares them.
type Turn struct{ path string }

// NewToolsRerunTurn is the turn the boxes whose slots are in slotDir take to
// rerun a commit only because kiln's tools changed (#414).
func NewToolsRerunTurn(slotDir string) *Turn {
	return &Turn{path: filepath.Join(slotDir, toolsRerunName)}
}

// TryTake takes the turn for holder, or fails with ports.ErrNoBuildSlot,
// naming who holds it.
func (t *Turn) TryTake(holder string) (ports.BuildSlot, error) {
	l, err := TryAcquire(t.path, holder)
	switch {
	case errors.Is(err, ErrBusy):
		return nil, fmt.Errorf("%w: another box's tools rerun holds the turn (%s)", ports.ErrNoBuildSlot, ReadHolder(t.path))
	case err != nil:
		return nil, fmt.Errorf("tools-rerun turn: %w", err)
	}
	return l, nil
}
