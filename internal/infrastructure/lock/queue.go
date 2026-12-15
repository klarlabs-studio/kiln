package lock

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// Queue is the machine's first-come line of builds waiting to start: one
// locked file per waiting build, in a directory every kiln process of the
// user shares.
//
// A ticket's name is its number in line, zero-padded, so the directory
// listing sorted by name is the line. Numbers come from a counter kept in the
// directory and taken under a lock, not from the clock: a clock stepped back
// by NTP or a sleeping laptop would otherwise let a newcomer join ahead of a
// build that had waited. The file is held with the same flock as a slot, for
// the same reason: a box agent killed while it waits leaves the line with its
// process. A ticket whose lock can be taken has no living owner, and whoever
// finds it removes it.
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

// seqFile holds the last number handed out. Hidden, so it is never mistaken
// for a ticket.
const seqFile = ".seq"

// Join puts holder at the back of the line.
//
// Under the counter's lock, so numbers are handed out and tickets appear in
// the same order. The ticket is locked under a hidden name and only then
// renamed into the line: a ticket visible in the line is always locked by its
// owner, so a sweeper can never mistake one being created for one whose owner
// died.
func (q *Queue) Join(holder string) (ports.QueueTicket, error) {
	if err := os.MkdirAll(q.dir, 0o750); err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	seq, err := os.OpenFile(filepath.Join(q.dir, seqFile), os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // kiln's own queue directory
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	defer func() { _ = seq.Close() }()
	if err := flock(seq); err != nil {
		return nil, fmt.Errorf("queue: lock the counter: %w", err)
	}
	defer func() { _ = unflock(seq) }()

	n, err := q.next(seq)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%020d", n)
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

// next advances the counter in seq, which the caller holds locked. Past the
// largest ticket in the directory too, so a lost or reset counter never hands
// out a number already in line, and a number is never reused while a file
// still carries it.
func (q *Queue) next(seq *os.File) (uint64, error) {
	raw, err := io.ReadAll(seq)
	if err != nil {
		return 0, fmt.Errorf("queue: read the counter: %w", err)
	}
	last, _ := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		return 0, fmt.Errorf("queue: %w", err)
	}
	for _, e := range entries {
		if n, err := strconv.ParseUint(e.Name(), 10, 64); err == nil {
			last = max(last, n)
		}
	}
	n := last + 1
	if err := seq.Truncate(0); err != nil {
		return 0, fmt.Errorf("queue: write the counter: %w", err)
	}
	if _, err := seq.WriteAt([]byte(strconv.FormatUint(n, 10)), 0); err != nil {
		return 0, fmt.Errorf("queue: write the counter: %w", err)
	}
	return n, nil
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
	// Ours now, so its owner is gone. A number is not handed out again while
	// a file carries it, so the name still means this file.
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
