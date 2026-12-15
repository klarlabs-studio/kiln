package lock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// ReservationTTL is how long a place nobody is waiting in is kept. Far longer
// than a box's tick interval, so a box that defers keeps its place until it
// comes back; short enough that a repository whose box was removed does not
// leave places behind for ever. A reservation holds nobody up while it lasts.
const ReservationTTL = 24 * time.Hour

// queueLockWait bounds the wait for the queue's lock when the caller has no
// deadline of its own: giving a place up must not hang behind a stopped
// process (#205).
const queueLockWait = 10 * time.Second

// queueLockPoll is how often a wait for the queue's lock tries again. The
// lock is held for one directory read and a few renames.
const queueLockPoll = 2 * time.Millisecond

// Queue is the machine's line of builds waiting to start: one file per place,
// in a directory every kiln process of the user shares.
//
// A place's name orders the line: its priority, its number, the hashes of
// the repository and ref it belongs to, and the sequence of the join that
// took it last, all fixed-width, so the directory sorted by name is the line.
// Numbers come from a counter, not the clock, so a clock stepped back cannot
// let a newcomer in ahead.
//
// A build waiting in its place holds the file's flock, so a process killed
// while it waits stops waiting with it. The file stays: a place belongs to a
// revision of a ref, and the revision that comes back for it takes it up
// again. A place nobody holds is a reservation; nobody waits behind one.
//
// Every change to the line, and every look at it, happens under one lock on
// the counter file, so a look never races a join for the same place. That
// lock is only ever tried, never waited on blindly: a stopped process holding
// it delays the others by their context, not for ever (#205).
type Queue struct {
	dir string
	ttl time.Duration
	now func() time.Time
}

// NewQueue returns the queue kept in dir. Every process that should share the
// line must use the same dir.
func NewQueue(dir string) *Queue {
	return &Queue{dir: dir, ttl: ReservationTTL, now: time.Now}
}

// QueueDirFor is where the line for the slots in slotDir lives: beside them,
// so a box that points KILN_SLOT_DIR elsewhere queues with the boxes it
// shares slots with.
func QueueDirFor(slotDir string) string {
	return filepath.Join(slotDir, "queue")
}

// seqFile holds the last number handed out, and its lock is the queue's.
// Hidden, so it is never mistaken for a place.
const seqFile = ".seq"

// joinPrefix marks a place being made, before it is renamed into the line.
const joinPrefix = ".join-"

// unkeyed stands in for the repository and ref of a place that is not kept.
const unkeyed = "000000000000"

// place is a place's name, parsed.
type place struct {
	priority  int
	number    uint64
	repo, ref string
	seq       uint64
}

func (p place) String() string {
	return fmt.Sprintf("%d-%020d-%s-%s-%020d", p.priority, p.number, p.repo, p.ref, p.seq)
}

func (p place) keyed() bool { return p.repo != unkeyed }

func (p place) sameRef(o place) bool {
	return p.keyed() && p.repo == o.repo && p.ref == o.ref
}

func parsePlace(name string) (place, bool) {
	parts := strings.Split(name, "-")
	if len(parts) != 5 {
		return place{}, false
	}
	prio, err1 := strconv.Atoi(parts[0])
	num, err2 := strconv.ParseUint(parts[1], 10, 64)
	seq, err3 := strconv.ParseUint(parts[4], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || len(parts[2]) != 12 || len(parts[3]) != 12 {
		return place{}, false
	}
	return place{priority: prio, number: num, repo: parts[2], ref: parts[3], seq: seq}, true
}

func hash12(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

// Join takes entry's place in line.
//
// A keyed entry whose ref already has a place takes that place's number, so
// a deferred or restarted build does not go to the back, and a newer head of
// the ref takes the place of an older one. A reservation of the ref is
// replaced; a build still waiting in it is left to see, at its next look,
// that it was superseded.
func (q *Queue) Join(ctx context.Context, entry ports.QueueEntry) (ports.QueueTicket, error) {
	var t *Ticket
	err := q.locked(ctx, func(seq *os.File) error {
		places, err := q.sweep()
		if err != nil {
			return err
		}
		me := place{priority: int(entry.Priority), repo: unkeyed, ref: unkeyed}
		if entry.Keyed() {
			me.repo, me.ref = hash12(entry.Repo), hash12(entry.Repo+"\x00"+entry.Ref)
		}
		inherited := false
		for _, p := range places {
			if !me.sameRef(p) {
				continue
			}
			if !inherited || p.number < me.number {
				me.number, inherited = p.number, true
			}
			if err := q.dropIfReserved(p); err != nil {
				return err
			}
		}
		next, err := q.next(seq, places)
		if err != nil {
			return err
		}
		if !inherited {
			me.number = next
		}
		me.seq = next
		t, err = q.create(me, entry)
		return err
	})
	return t, err
}

// create makes the place's file, locked, and only then renames it into the
// line: a place in the line is never one being made.
func (q *Queue) create(p place, e ports.QueueEntry) (*Ticket, error) {
	hidden := filepath.Join(q.dir, joinPrefix+strconv.FormatUint(p.seq, 10))
	f, err := os.OpenFile(hidden, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // kiln's own queue directory
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	if err := tryFlock(f); err != nil {
		_ = f.Close()
		_ = os.Remove(hidden)
		return nil, fmt.Errorf("queue: %w", err)
	}
	body := fmt.Sprintf("pid=%d\nsince=%s\ncommand=%s\nrepo=%s\nref=%s\nsha=%s\n",
		os.Getpid(), q.now().UTC().Format(time.RFC3339), e.Holder, e.Repo, e.Ref, e.SHA)
	if _, err := f.WriteAt([]byte(body), 0); err != nil {
		_ = f.Close()
		_ = os.Remove(hidden)
		return nil, fmt.Errorf("queue: %w", err)
	}
	if err := os.Rename(hidden, filepath.Join(q.dir, p.String())); err != nil {
		_ = f.Close()
		_ = os.Remove(hidden)
		return nil, fmt.Errorf("queue: %w", err)
	}
	return &Ticket{q: q, file: f, me: p}, nil
}

// next advances the counter in seq. Past every number and sequence in line
// too, so a lost or reset counter never hands out one already taken.
func (q *Queue) next(seq *os.File, places []place) (uint64, error) {
	if _, err := seq.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("queue: read the counter: %w", err)
	}
	raw, err := io.ReadAll(seq)
	if err != nil {
		return 0, fmt.Errorf("queue: read the counter: %w", err)
	}
	last, _ := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	for _, p := range places {
		last = max(last, p.number, p.seq)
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

// locked runs fn holding the queue's lock, trying for it until ctx ends.
func (q *Queue) locked(ctx context.Context, fn func(seq *os.File) error) error {
	if err := os.MkdirAll(q.dir, 0o750); err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	seq, err := os.OpenFile(filepath.Join(q.dir, seqFile), os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // kiln's own queue directory
	if err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	defer func() { _ = seq.Close() }()
	for {
		err := tryFlock(seq)
		if err == nil {
			break
		}
		if !errors.Is(err, errWouldBlock) {
			return fmt.Errorf("queue: lock: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("queue: waiting for the queue's lock: %w", ctx.Err())
		case <-time.After(queueLockPoll):
		}
	}
	defer func() { _ = unflock(seq) }()
	return fn(seq)
}

// lockedBounded is locked for a caller with no context of its own.
func (q *Queue) lockedBounded(fn func(seq *os.File) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), queueLockWait)
	defer cancel()
	return q.locked(ctx, fn)
}

// sweep lists the line, dropping what nobody will come back for: a place
// that is not keyed whose process is gone, a reservation past its TTL, and a
// place left half made. The caller holds the queue's lock.
func (q *Queue) sweep() ([]place, error) {
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	var places []place
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, joinPrefix) {
			_, _ = q.removeIfFree(name, func(os.FileInfo) bool { return true })
			continue
		}
		p, ok := parsePlace(name)
		if !ok {
			continue
		}
		expired := func(info os.FileInfo) bool {
			return !p.keyed() || q.now().Sub(info.ModTime()) > q.ttl
		}
		removed, err := q.removeIfFree(name, expired)
		if err != nil {
			return nil, err
		}
		if !removed {
			places = append(places, p)
		}
	}
	sort.Slice(places, func(i, j int) bool { return places[i].String() < places[j].String() })
	return places, nil
}

// removeIfFree removes the file name when nobody holds it and drop says so.
func (q *Queue) removeIfFree(name string, drop func(os.FileInfo) bool) (bool, error) {
	path := filepath.Join(q.dir, name)
	held, info, err := q.probe(path)
	if err != nil || held || info == nil || !drop(info) {
		return false, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("queue: %w", err)
	}
	return true, nil
}

// probe reports whether a process holds the file at path. A file gone since
// the listing is neither held nor there (nil info).
func (q *Queue) probe(path string) (bool, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // a name read from kiln's own queue directory
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("queue: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, nil, fmt.Errorf("queue: %w", err)
	}
	switch err := tryFlock(f); {
	case errors.Is(err, errWouldBlock):
		return true, info, nil
	case err != nil:
		return false, nil, fmt.Errorf("queue: %s: %w", path, err)
	}
	_ = unflock(f)
	return false, info, nil
}

// dropIfReserved removes p when it is a reservation; a place somebody waits
// in is theirs to leave.
func (q *Queue) dropIfReserved(p place) error {
	_, err := q.removeIfFree(p.String(), func(os.FileInfo) bool { return true })
	return err
}

// Ticket is one place in the Queue.
type Ticket struct {
	q    *Queue
	file *os.File
	me   place
}

// Look reports the line as it stands.
func (t *Ticket) Look(ctx context.Context) (ports.QueueView, error) {
	var view ports.QueueView
	err := t.q.locked(ctx, func(*os.File) error {
		places, err := t.q.sweep()
		if err != nil {
			return err
		}
		// The current head of each ref: the last to join it.
		latest := map[string]uint64{}
		for _, p := range places {
			if p.keyed() {
				k := p.repo + p.ref
				latest[k] = max(latest[k], p.seq)
			}
		}
		mine := t.me.String()
		for _, p := range places {
			name := p.String()
			if name == mine {
				continue
			}
			if p.keyed() && p.seq < latest[p.repo+p.ref] && !t.me.sameRef(p) {
				// A superseded head, about to leave: the ref's place is
				// its newer head's, counted once.
				continue
			}
			if t.me.sameRef(p) {
				if p.seq > t.me.seq {
					view.Superseded = true
				}
				// An older revision of this ref, still waiting, is
				// about to find it was superseded: not a place ahead.
				continue
			}
			if name > mine {
				continue
			}
			view.Place++
			path := filepath.Join(t.q.dir, name)
			held, _, err := t.q.probe(path)
			if err != nil {
				return err
			}
			if held {
				view.Ahead = append(view.Ahead, ReadHolder(path).String())
			}
		}
		return nil
	})
	return view, err
}

// Start leaves the line because the build took a slot, and moves the same
// repository's reservations to the back, in their order.
func (t *Ticket) Start(ctx context.Context) error {
	if t.file == nil {
		return nil
	}
	return t.q.locked(ctx, func(seq *os.File) error {
		t.remove()
		places, err := t.q.sweep()
		if err != nil {
			return err
		}
		for _, p := range places {
			if !p.keyed() || p.repo != t.me.repo {
				continue
			}
			held, info, err := t.q.probe(filepath.Join(t.q.dir, p.String()))
			if err != nil {
				return err
			}
			if held || info == nil {
				continue
			}
			moved := p
			if moved.number, err = t.q.next(seq, places); err != nil {
				return err
			}
			if err := os.Rename(filepath.Join(t.q.dir, p.String()), filepath.Join(t.q.dir, moved.String())); err != nil {
				return fmt.Errorf("queue: %w", err)
			}
		}
		return nil
	})
}

// Keep stops waiting and leaves a reservation, dated now so its TTL runs
// from the last time anybody waited in it. A place that is not keyed is
// given up instead.
func (t *Ticket) Keep() error {
	if t.file == nil {
		return nil
	}
	if !t.me.keyed() {
		return t.Leave()
	}
	return t.q.lockedBounded(func(*os.File) error {
		now := t.q.now()
		_ = os.Chtimes(filepath.Join(t.q.dir, t.me.String()), now, now)
		t.release()
		return nil
	})
}

// Leave gives the place up. Safe to call twice, and after Start or Keep:
// then the place is no longer this ticket's to give.
func (t *Ticket) Leave() error {
	if t.file == nil {
		return nil
	}
	return t.q.lockedBounded(func(*os.File) error {
		t.remove()
		return nil
	})
}

// remove takes the place out of the line and stops holding it. The caller
// holds the queue's lock.
func (t *Ticket) remove() {
	_ = os.Remove(filepath.Join(t.q.dir, t.me.String()))
	t.release()
}

func (t *Ticket) release() {
	_ = unflock(t.file)
	_ = t.file.Close()
	t.file = nil
}
