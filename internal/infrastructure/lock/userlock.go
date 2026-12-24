package lock

import (
	"errors"
	"fmt"
	"path/filepath"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// UserRunLock is the run lock of a user several boxes run as (ADR 0017
// amendment 1): one run of the user at a time, so one box's sweep of the
// user's processes never stops a sibling's build.
//
// The repository lock's flock, in the user's home: the kernel drops it when
// the holding process ends, however it ends, so no file left behind ever
// means "held". The file holds only the holder record, for the message.
type UserRunLock struct {
	path string
}

// NewUserRunLock is the user run lock at path.
func NewUserRunLock(path string) *UserRunLock {
	return &UserRunLock{path: path}
}

// UserRunLockPath is where the run lock of the user whose home is home
// lives.
func UserRunLockPath(home string) string {
	return filepath.Join(home, ".kiln", "user.lock")
}

// TryAcquire takes the lock without waiting. A lock another run holds is
// ports.ErrUserBusy wrapped with ports.ErrNoBuildSlot, naming the holder:
// a deferral to every caller, as a full machine is.
func (u *UserRunLock) TryAcquire(holder string) (ports.BuildSlot, error) {
	l, err := TryAcquire(u.path, holder)
	if errors.Is(err, ErrBusy) {
		return nil, fmt.Errorf("%w: %w: %s", ports.ErrNoBuildSlot, ports.ErrUserBusy, ReadHolder(u.path))
	}
	if err != nil {
		return nil, fmt.Errorf("user run lock: %w", err)
	}
	return l, nil
}
