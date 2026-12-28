package lock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// DefaultSlotWait bounds how long a build waits for its turn and a machine
// slot before it is deferred to the next tick. Half the half-hour box
// interval: long enough that a typical build ahead of it finishes and the job
// runs this tick, short enough that a box never stacks a second tick behind
// it. The admission gate does the waiting; the slots only answer at once.
const DefaultSlotWait = 15 * time.Minute

// Slots is a machine-wide counting semaphore made of N lock files.
//
// The same flock as the repository lock, for the same reason: the kernel
// drops a slot when its process dies, so a box agent killed mid-build hands
// its capacity back without anyone deleting a file. A counter in a file would
// leak a slot on every crash until the machine could build nothing at all.
type Slots struct {
	dir string
	n   int
}

// NewSlots returns n slots under dir. n <= 0 means no limit. Every process
// that should share the limit must use the same dir.
func NewSlots(dir string, n int) *Slots {
	return &Slots{dir: dir, n: n}
}

// DefaultSlotDir is where the machine's slots live: the user's cache
// directory, which every launchd agent and cron job of one user shares.
// Per-user rather than system-wide because kiln never runs as root and a
// world-writable lock directory would let any account starve the builds.
func DefaultSlotDir() string {
	base, err := os.UserCacheDir()
	if err != nil || !filepath.IsAbs(base) {
		base = os.TempDir()
	}
	return filepath.Join(base, "kiln", "slots")
}

// TryAcquire takes the first free slot without waiting.
func (s *Slots) TryAcquire(holder string) (ports.BuildSlot, error) {
	if s.n <= 0 {
		return unlimited{}, nil
	}
	for i := range s.n {
		l, err := TryAcquire(s.path(i), holder)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, ErrBusy) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%w: %d of %d in use by %s",
		ports.ErrNoBuildSlot, s.n, s.n, s.holders())
}

// Probe reports whether a slot is free without keeping one. It takes each
// slot's lock for as long as one flock call and its release, writing nothing,
// so a holder record is never touched. A TryAcquire elsewhere that lands in
// that instant finds the slot busy and looks again at its next poll.
func (s *Slots) Probe() error {
	if s.n <= 0 {
		return nil
	}
	for i := range s.n {
		free, err := probe(s.path(i))
		if err != nil {
			return err
		}
		if free {
			return nil
		}
	}
	return fmt.Errorf("%w: %d of %d in use by %s",
		ports.ErrNoBuildSlot, s.n, s.n, s.holders())
}

// StartedWithin reports whether a slot other than own is held and was taken
// less than d before now, by its holder record: a build so fresh that the
// load average does not show it yet (#414). The record only ever makes a
// build wait longer: a slot free, or a time that can't be read or lies
// ahead, counts as no fresh start.
func (s *Slots) StartedWithin(own ports.BuildSlot, d time.Duration, now time.Time) bool {
	ownPath := ""
	if l, ok := own.(*Lock); ok {
		ownPath = l.path
	}
	for i := range s.n {
		p := s.path(i)
		if p == ownPath {
			continue
		}
		if free, err := probe(p); err != nil || free {
			continue
		}
		since := ReadHolder(p).Since
		if age := now.Sub(since); !since.IsZero() && age >= 0 && age < d {
			return true
		}
	}
	return false
}

// probe reports whether the lock at path is free. A slot never taken has no
// file yet, and is free.
func probe(path string) (bool, error) {
	e, err := openEntry(path, os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("slots: open %s: %w", path, err)
	}
	f := e.File
	defer func() { _ = f.Close() }()
	switch err := tryFlock(f); {
	case errors.Is(err, errWouldBlock):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("slots: %s: %w", path, err)
	}
	_ = unflock(f)
	return true, nil
}

func (s *Slots) path(i int) string {
	return filepath.Join(s.dir, strconv.Itoa(i))
}

// holders describes who occupies the slots, for the log line that explains
// why a build is waiting.
func (s *Slots) holders() string {
	names := make([]string, 0, s.n)
	for i := range s.n {
		names = append(names, ReadHolder(s.path(i)).String())
	}
	return strings.Join(names, "; ")
}

// unlimited is the slot handed out when there is no limit.
type unlimited struct{}

func (unlimited) Release() error { return nil }
