package lock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// Queue is the machine's first-come line of builds waiting to start: one
// locked file per waiting build, in a directory every kiln process of the
// user shares.
//
// A ticket's name is the time it joined, then the process and a counter, all
// zero-padded, so the directory listing sorted by name is the line. The file
// is held with the same flock as a slot, for the same reason: a box agent
// killed while it waits leaves the line with its process. A ticket whose lock
// can be taken has no living owner, and whoever finds it removes it.
type Queue struct {
	dir string
}

// NewQueue returns the queue kept in dir. Every process that should share the
// line must use the same dir.
func NewQueue(dir string) *Queue {
	return &Queue{dir: dir}
}

// QueueDirFor is where the line for the slots in slotDir lives: beside them,
// so a box that points KILN_SLOT_DIR elsewhere queues with the boxes it
// shares slots with.
func QueueDirFor(slotDir string) string {
	return filepath.Join(slotDir, "queue")
}

// joined numbers this process's tickets, so two joins in the same clock tick
// still get distinct names in the order they were made.
var joined atomic.Uint64

// Join puts holder at the back of the line.
//
// The ticket is locked under a hidden name and only then renamed into the
// line. A ticket visible in the line is always locked by its owner, so a
// sweeper can never mistake one that is being created for one whose owner
// died.
func (q *Queue) Join(holder string) (ports.QueueTicket, error) {
	n := joined.Add(1)
	name := fmt.Sprintf("%020d-%010d-%010d", time.Now().UnixNano(), os.Getpid(), n)
	hidden := filepath.Join(q.dir, "."+name)
	l, err := TryAcquire(hidden, holder)
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	final := filepath.Join(q.dir, name)
	if err := os.Rename(hidden, final); err != nil {
		_ = os.Remove(hidden)
		_ = l.Release()
		return nil, fmt.Errorf("queue: %w", err)
	}
	l.path = final
	return &Ticket{lock: l, name: name, dir: q.dir}, nil
}

// Ticket is one held place in the Queue.
type Ticket struct {
	lock *Lock
	name string
	dir  string
}

// Ahead names the holders of the live tickets that joined before this one,
// first in line first, and removes the dead ones it passes.
func (t *Ticket) Ahead() ([]string, error) {
	entries, err := os.ReadDir(t.dir)
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if n := e.Name(); !strings.HasPrefix(n, ".") && n < t.name {
			names = append(names, n)
		}
	}
	sort.Strings(names)

	var ahead []string
	for _, n := range names {
		path := filepath.Join(t.dir, n)
		live, err := sweep(path)
		if err != nil {
			return nil, err
		}
		if live {
			ahead = append(ahead, ReadHolder(path).String())
		}
	}
	return ahead, nil
}

// sweep reports whether the ticket at path has a living owner, and removes it
// if it has none.
func sweep(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // a name read from kiln's own queue directory
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil // left the line since the listing
	}
	if err != nil {
		return false, fmt.Errorf("queue: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	err = tryFlock(f)
	if errors.Is(err, errWouldBlock) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("queue: %s: %w", path, err)
	}
	// Ours now, so its owner is gone. Names are never reused, so the name
	// still means this file.
	_ = os.Remove(path)
	_ = unflock(f)
	return false, nil
}

// Leave gives the place up: the name leaves the line before the lock is
// dropped, so nobody ever sees it unlocked. Safe to call twice.
func (t *Ticket) Leave() error {
	if t.lock == nil || t.lock.file == nil {
		return nil
	}
	if err := os.Remove(t.lock.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		_ = t.lock.Release()
		return fmt.Errorf("queue: leave: %w", err)
	}
	return t.lock.Release()
}
