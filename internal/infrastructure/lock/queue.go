package lock

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// ReservationTTL is how long a place nobody is waiting in is kept. Far longer
// than a box's tick interval, so a box that defers keeps its place until it
// comes back; short enough that a repository whose box was removed does not
// leave places behind for ever. A reservation holds nobody up while it lasts,
// but the box that just built, for HandoffGrace.
const ReservationTTL = 24 * time.Hour

// The box whose build ran last waits for another box's reservation before it
// builds again (#217).
//
// A box that finds the machine full waits DefaultSlotWait, keeps its place
// and goes until its next tick. Its reservation held nobody up, so the box
// holding the slot, done with one pull request, took the slot again for the
// next within milliseconds, before the deferred box was back: on 2026-12-16
// one box built PR after PR for two hours while two others deferred every
// tick. The box that built last now waits for another box's reservation
// until that box is due back:
//
//   - A reservation that says when its box ticks next (ports.QueueEntry.Due)
//     is waited for until then and HandoffSlack more, for a tick launchd
//     starts late or a slow fetch. Never past HandoffMax after it was kept.
//   - One that does not, from a box installed before boxes knew their
//     interval, is waited for HandoffGrace after it was kept. On a half-hour
//     interval such a box waited DefaultSlotWait in its tick and is back
//     about a quarter of an hour after it kept its place: the grace is that
//     and HandoffSlack.
//
// A reservation nobody comes back for holds the slot idle no longer than
// that, counted from when it was kept, which is before the slot was released.
const (
	HandoffSlack = 5 * time.Minute
	HandoffGrace = DefaultSlotWait + HandoffSlack
	HandoffMax   = 30 * time.Minute
)

// queueLockWait bounds every wait for the queue's lock, whatever the caller's
// own deadline. The lock is held for a directory read and a few renames: a
// holder that keeps it this long is stopped, and a box must not hang behind
// it, nor a build that already has its slot (#205).
const queueLockWait = 10 * time.Second

// queueLockPoll is how often a wait for the queue's lock tries again. The
// lock is held for one directory read and a few renames.
const queueLockPoll = 2 * time.Millisecond

// Queue is the machine's line of builds waiting to start: one file per place,
// in a directory every kiln process of the user shares.
//
// A place's name orders the line: its priority, its number, the hashes of
// the repository and ref it belongs to, and the sequence of the join that
// took it last. Numbers come from a counter, not the clock, so a clock
// stepped back cannot let a newcomer in ahead. The revision a place is for
// is in the file, with its holder.
//
// Names start with a letter. The release before (#197) named places by bare
// number, counted every name sorting before its own as ahead and removed
// those nobody held: a letter sorts after every number, so a box not yet
// upgraded never sees, and never removes, a place it would not understand.
// Its own places are read here as places without a ref, at the front
// priority, so the boxes that are upgraded still wait behind them.
//
// A build waiting in its place holds the file's flock, so a process killed
// while it waits stops waiting with it. The file stays: a place belongs to a
// revision of a ref, and the revision that comes back for it takes it up
// again. A place nobody holds is a reservation; nobody waits behind one but
// the box that just built (HandoffGrace).
//
// Every change to the line, and every look at it, happens under one lock on
// the counter file, so a look never races a join for the same place. That
// lock is only ever tried, never waited on blindly: a stopped process holding
// it delays the others by their context, not for ever (#205).
type Queue struct {
	dir      string
	ttl      time.Duration
	grace    time.Duration
	slack    time.Duration
	lockWait time.Duration
	now      func() time.Time

	// salt keys the hashes in place names when the line is shared (#288);
	// nil in a box's own line. Read each time the queue's lock is taken.
	mu   sync.Mutex
	salt []byte
}

// NewQueue returns the queue kept in dir. Every process that should share the
// line must use the same dir.
func NewQueue(dir string) *Queue {
	return &Queue{
		dir: dir, ttl: ReservationTTL, grace: HandoffGrace, slack: HandoffSlack,
		lockWait: queueLockWait, now: time.Now,
	}
}

// WithHandoff sets how long the box that built last waits for another box's
// reservation, in place of HandoffGrace and HandoffSlack. For a test that
// cannot wait minutes; every box on a machine must use the same.
func (q *Queue) WithHandoff(grace, slack time.Duration) *Queue {
	q.grace, q.slack = grace, slack
	return q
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

// turnFile names the repository whose build started last: the box that just
// had its turn (#217). Hidden, so it is never mistaken for a place.
const turnFile = ".turn"

// joinPrefix marks a place being made, before it is renamed into the line.
const joinPrefix = ".join-"

// unkeyed stands in for the repository and ref of a place that is not kept.
const unkeyed = "000000000000"

// placePrefix starts every place's name; see Queue.
const placePrefix = "q"

// place is a place's name, parsed, and the revision its file says it is for.
type place struct {
	priority  int
	number    uint64
	repo, ref string
	seq       uint64
	// legacy is a place named by the release before: its bare number.
	legacy bool
	// sha is the revision waiting, read from the file. Not in the name.
	sha string
	// due is when its box says it asks again, read from the file; zero
	// when it does not say.
	due time.Time
}

func (p place) String() string {
	if p.legacy {
		return fmt.Sprintf("%020d", p.number)
	}
	return fmt.Sprintf("%s%d-%020d-%s-%s-%020d", placePrefix, p.priority, p.number, p.repo, p.ref, p.seq)
}

func (p place) keyed() bool { return p.repo != unkeyed }

func (p place) sameRef(o place) bool {
	return p.keyed() && p.repo == o.repo && p.ref == o.ref
}

// key names p's ref.
func (p place) key() string { return p.repo + p.ref }

// before orders the line: priority, then number, then the rest of the name,
// so a ref's places stand together in the order they joined.
func (p place) before(o place) bool {
	if p.priority != o.priority {
		return p.priority < o.priority
	}
	if p.number != o.number {
		return p.number < o.number
	}
	if p.repo != o.repo {
		return p.repo < o.repo
	}
	if p.ref != o.ref {
		return p.ref < o.ref
	}
	return p.seq < o.seq
}

func parsePlace(name string) (place, bool) {
	if len(name) == 20 {
		// The release before's place: its number, nothing more.
		if n, err := strconv.ParseUint(name, 10, 64); err == nil {
			return place{number: n, repo: unkeyed, ref: unkeyed, seq: n, legacy: true}, true
		}
	}
	rest, ok := strings.CutPrefix(name, placePrefix)
	if !ok {
		return place{}, false
	}
	parts := strings.Split(rest, "-")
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

// readPlace is the revision the place file at path is for, and when its box
// says it asks again; empty and zero when the file says none.
func readPlace(path string) (sha string, due time.Time) {
	data, err := readEntry(filepath.Clean(path))
	if err != nil {
		return "", time.Time{}
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "sha="); ok {
			sha = v
		}
		if v, ok := strings.CutPrefix(line, "due="); ok {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				due = t
			}
		}
	}
	return sha, due
}

// The names of the files in the queue's directory. Each part of a place's
// name is a number or a hash kiln computed, never text from the repository
// or the caller; these patterns hold the queue to that.
var (
	placeName  = regexp.MustCompile(`^` + placePrefix + `[0-9]{1,3}-[0-9]{20}-[0-9a-f]{12}-[0-9a-f]{12}-[0-9]{20}$`)
	legacyName = regexp.MustCompile(`^[0-9]{20}$`)
	joinName   = regexp.MustCompile(`^` + regexp.QuoteMeta(joinPrefix) + `[0-9]{1,20}$`)
)

// validName reports whether name is one of the queue's own files: a place,
// a place of the release before, a place being made, or the counter. A name
// with a separator or a dot-dot is none of them, so no path built from a
// valid name leaves the queue's directory.
func validName(name string) bool {
	if name == "" || filepath.Base(name) != name {
		return false
	}
	return name == seqFile || name == turnFile || placeName.MatchString(name) ||
		legacyName.MatchString(name) || joinName.MatchString(name)
}

// path is the file name in the queue's directory, or an error when name is
// not one of the queue's own.
func (q *Queue) path(name string) (string, error) {
	if !validName(name) {
		return "", fmt.Errorf("queue: %q is not a name in the build queue", name)
	}
	return filepath.Join(q.dir, name), nil
}

func hash12(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:6])
}

// hash is hash12 keyed with the shared line's salt (HMAC-SHA256), or
// hash12 in a box's own line.
func (q *Queue) hash(s string) string {
	q.mu.Lock()
	salt := q.salt
	q.mu.Unlock()
	if salt == nil {
		return hash12(s)
	}
	m := hmac.New(sha256.New, salt)
	_, _ = m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil)[:6])
}

// Join takes entry's place in line, to wait in it.
//
// A keyed entry whose ref already has a place takes that place's number, so
// a deferred or restarted build does not go to the back. Which revision the
// place is for is settled by the ref's head in line, the revision that joined
// it last:
//
//   - the same revision takes the place up again and supersedes nobody;
//   - a revision entry.Supersedes says is newer takes the place over: the
//     ref's reservations are replaced, and a build still waiting for an older
//     revision sees, at its next look, that it was superseded;
//   - any other revision yields: Join returns ports.ErrSuperseded and the
//     line is left as it was.
func (q *Queue) Join(ctx context.Context, entry ports.QueueEntry) (ports.QueueTicket, error) {
	var t *Ticket
	err := q.locked(ctx, func(seq *slotEntry) error {
		places, err := q.sweep()
		if err != nil {
			return err
		}
		me := q.placeFor(entry)
		inherited, err := q.claim(&me, entry, places)
		if err != nil {
			return err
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
	if err != nil {
		return nil, err
	}
	return t, nil
}

// Reserve keeps entry's place without waiting in it and returns how many
// places are ahead.
//
// A revision older than the ref's head in line yields, as in Join. Otherwise
// a build waiting for entry's ref keeps the place, whichever revision it is
// for: it is the build that starts, and a tick that found the machine busy
// is not the one to stop it. With nobody waiting, the ref's place is settled
// as in Join, and left unheld. A place that is not keyed is not kept: Reserve only
// counts the places it would stand behind.
func (q *Queue) Reserve(ctx context.Context, entry ports.QueueEntry) (int, error) {
	var n int
	err := q.locked(ctx, func(seq *slotEntry) error {
		places, err := q.sweep()
		if err != nil {
			return err
		}
		me := q.placeFor(entry)
		if !entry.Keyed() {
			me.number = math.MaxUint64
			view, err := q.view(places, me)
			n = view.Place
			return err
		}
		if head, ok := headOf(me, places); ok {
			takes, err := q.supersedes(entry, head)
			if err != nil {
				return err
			}
			if !takes {
				return ports.ErrSuperseded
			}
		}
		if waiting, ok, err := q.waitingFor(me, places); err != nil || ok {
			if err == nil {
				var view ports.QueueView
				view, err = q.view(places, waiting)
				n = view.Place
			}
			return err
		}
		if head, ok := headOf(me, places); ok && head.sha == entry.SHA {
			// Already reserved for this revision: dated now, so its TTL
			// runs from the last time the ref asked.
			path, err := q.path(head.String())
			if err != nil {
				return err
			}
			// When its box asks next, as this tick says.
			if e, err := openEntry(path, os.O_RDWR, 0); err == nil {
				_ = e.replace([]byte(q.body(entry)))
				_ = e.touch(q.now())
				_ = e.Close()
			}
			view, err := q.view(places, head)
			n = view.Place
			return err
		}
		inherited, err := q.claim(&me, entry, places)
		if err != nil {
			return err
		}
		next, err := q.next(seq, places)
		if err != nil {
			return err
		}
		if !inherited {
			me.number = next
		}
		me.seq = next
		t, err := q.create(me, entry)
		if err != nil {
			return err
		}
		t.release()
		if places, err = q.sweep(); err != nil {
			return err
		}
		view, err := q.view(places, me)
		n = view.Place
		return err
	})
	return n, err
}

// Others counts the places in line that are not entry's ref's own (#412):
// waited in, reserved by a deferred build, or a run by hand, which has no
// ref and so is never entry's own.
func (q *Queue) Others(ctx context.Context, entry ports.QueueEntry) (int, error) {
	n := 0
	err := q.locked(ctx, func(*slotEntry) error {
		places, err := q.sweep()
		if err != nil {
			return err
		}
		me := q.placeFor(entry)
		for _, p := range places {
			if !me.sameRef(p) {
				n++
			}
		}
		return nil
	})
	return n, err
}

// Withdraw removes entry's revision's places nobody waits in: a rerun held for
// an idle machine keeps no place, so it never counts against another's
// idle check (#414). A place a build waits in is held, and stays.
func (q *Queue) Withdraw(ctx context.Context, entry ports.QueueEntry) error {
	return q.locked(ctx, func(*slotEntry) error {
		places, err := q.sweep()
		if err != nil {
			return err
		}
		me := q.placeFor(entry)
		for _, p := range places {
			// The held revision's own place only: a newer one of the ref,
			// another box's, keeps its place.
			if me.sameRef(p) && p.sha == entry.SHA {
				if _, err := q.removeIfFree(p.String(), func(os.FileInfo) bool { return true }); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (q *Queue) placeFor(entry ports.QueueEntry) place {
	me := place{priority: int(entry.Priority), repo: unkeyed, ref: unkeyed, sha: entry.SHA}
	if entry.Keyed() {
		me.repo, me.ref = q.hash(entry.Repo), q.hash(entry.Repo+"\x00"+entry.Ref)
	}
	return me
}

// claim settles me's ref's place for entry, as Join describes: it sets the
// number me inherits, if any, and drops the ref's reservations me replaces.
// The caller holds the queue's lock.
func (q *Queue) claim(me *place, entry ports.QueueEntry, places []place) (bool, error) {
	if !me.keyed() {
		return false, nil
	}
	head, ok := headOf(*me, places)
	if !ok {
		return false, nil
	}
	takes, err := q.supersedes(entry, head)
	if err != nil {
		return false, err
	}
	if !takes {
		return false, ports.ErrSuperseded
	}
	inherited := false
	for _, p := range places {
		if !me.sameRef(p) {
			continue
		}
		if !inherited || p.number < me.number {
			me.number, inherited = p.number, true
		}
		// The ref's reservations are this revision's now, or an older
		// one's: either way replaced. A build waiting in one is left to
		// leave.
		if err := q.dropIfReserved(p); err != nil {
			return false, err
		}
	}
	return inherited, nil
}

// supersedes reports whether entry may take the place of head, the place
// of the revision its ref's place is for. The same revision may: it is
// itself. A file that names no revision is not one entry could be older
// than. A revision a box's tick just fetched may take a reservation nobody
// waits in: the tick knows the ref's head, and the ref may have been
// rewound to an ancestor of the one reserved. Otherwise entry.Supersedes
// decides.
func (q *Queue) supersedes(entry ports.QueueEntry, head place) (bool, error) {
	if head.sha == entry.SHA || head.sha == "" {
		return true, nil
	}
	if entry.Fetched {
		held, _, err := q.probe(head.String())
		if err != nil {
			return false, err
		}
		if !held {
			return true, nil
		}
	}
	return entry.Supersedes != nil && entry.Supersedes(head.sha), nil
}

// headOf is the place of me's ref that joined last: the revision the ref's
// place is for.
func headOf(me place, places []place) (place, bool) {
	var head place
	found := false
	for _, p := range places {
		if me.sameRef(p) && (!found || p.seq > head.seq) {
			head, found = p, true
		}
	}
	return head, found
}

// waitingFor is the place a build waits in for the revision me's ref's
// place is for. A build still waiting for an older revision does not count:
// it is about to find it was superseded.
func (q *Queue) waitingFor(me place, places []place) (place, bool, error) {
	head, ok := headOf(me, places)
	if !ok {
		return place{}, false, nil
	}
	var waiting place
	found := false
	for _, p := range places {
		if !me.sameRef(p) || p.sha != head.sha {
			continue
		}
		held, _, err := q.probe(p.String())
		if err != nil {
			return place{}, false, err
		}
		if held && (!found || p.seq > waiting.seq) {
			waiting, found = p, true
		}
	}
	return waiting, found, nil
}

// create makes the place's file, locked, and only then renames it into the
// line: a place in the line is never one being made.
func (q *Queue) create(p place, e ports.QueueEntry) (*Ticket, error) {
	hidden, err := q.path(joinPrefix + strconv.FormatUint(p.seq, 10))
	if err != nil {
		return nil, err
	}
	final, err := q.path(p.String())
	if err != nil {
		return nil, err
	}
	made, err := openEntry(hidden, os.O_RDWR|os.O_CREATE|os.O_EXCL, fileMode(q.dir))
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	f := made.File
	if err := tryFlock(f); err != nil {
		_ = f.Close()
		_ = os.Remove(hidden)
		return nil, fmt.Errorf("queue: %w", err)
	}
	if _, err := f.WriteAt([]byte(q.body(e)), 0); err != nil {
		_ = f.Close()
		_ = os.Remove(hidden)
		return nil, fmt.Errorf("queue: %w", err)
	}
	if err := os.Rename(hidden, final); err != nil {
		_ = f.Close()
		_ = os.Remove(hidden)
		return nil, fmt.Errorf("queue: %w", err)
	}
	return &Ticket{q: q, file: f, me: p}, nil
}

// body is what a place's file says: who waits in it, for which revision, and
// when its box asks again, if it knows.
func (q *Queue) body(e ports.QueueEntry) string {
	holder, repo, ref := e.Holder, e.Repo, e.Ref
	if sharedDir(q.dir) {
		// Every member of the group reads the line: the revision, which
		// the place's own box compares, and nothing that names the
		// repository, its path or its pull request (review of #284).
		holder, repo, ref = sharedHolder(), "", ""
	}
	body := fmt.Sprintf("pid=%d\nsince=%s\ncommand=%s\nrepo=%s\nref=%s\nsha=%s\n",
		os.Getpid(), q.now().UTC().Format(time.RFC3339), holder, repo, ref, e.SHA)
	if !e.Due.IsZero() {
		body += "due=" + e.Due.UTC().Format(time.RFC3339) + "\n"
	}
	return body
}

// view is the line as a build in place me sees it. me need not be in it.
//
// Each ref counts once, at its head: a build still waiting for an older
// revision is about to find it was superseded. A ref's other revisions are
// not ahead of me; a newer one means me was superseded. The same revision
// waiting twice, from two checkouts, is two builds, in join order.
func (q *Queue) view(places []place, me place) (ports.QueueView, error) {
	var view ports.QueueView
	turn := q.turn()
	heads := map[string]place{}
	for _, p := range places {
		if h, ok := heads[p.key()]; p.keyed() && (!ok || p.seq > h.seq) {
			heads[p.key()] = p
		}
	}
	mine := me.String()
	for _, p := range places {
		if p.String() == mine {
			continue
		}
		if p.keyed() && p.sha != heads[p.key()].sha {
			continue // superseded, about to leave
		}
		if me.sameRef(p) && p.sha != me.sha {
			if p.seq > me.seq {
				view.Superseded = true
			}
			continue
		}
		if !goesBefore(p, me, turn) {
			continue
		}
		held, info, err := q.probe(p.String())
		if err != nil {
			return ports.QueueView{}, err
		}
		path, err := q.path(p.String())
		if err != nil {
			return ports.QueueView{}, err
		}
		handOver := q.handsOver(p, me, turn, info)
		if !held && !handOver && !p.before(me) {
			// Ahead only by the turn, with nobody to hand over to: a
			// reservation whose box is overdue is not ahead.
			continue
		}
		view.Place++
		switch {
		case held:
			view.Ahead = append(view.Ahead, ReadHolder(path).String())
		case handOver:
			view.Ahead = append(view.Ahead, ReadHolder(path).String()+", deferred until its next tick")
		}
	}
	return view, nil
}

// goesBefore orders p and me in line, given turn, the repository whose build
// started last. Priority first, as ever. Within a priority the box that just
// had its turn goes behind every other box's places, whatever their numbers:
// its next build waits until the boxes that waited during its last one have
// had theirs (#217). Otherwise the line's own order.
func goesBefore(p, me place, turn string) bool {
	if p.priority != me.priority {
		return p.priority < me.priority
	}
	if turn != "" {
		if pLast, meLast := p.repo == turn, me.repo == turn; pLast != meLast {
			return meLast
		}
	}
	return p.before(me)
}

// handsOver reports whether me, of the box that just had its turn, waits for
// p, a reservation nobody waits in: another box's place whose box is due back
// (#217). A reservation holds up no other build.
func (q *Queue) handsOver(p, me place, turn string, info os.FileInfo) bool {
	if turn == "" || me.repo != turn || p.repo == turn || !p.keyed() || info == nil {
		return false
	}
	return q.fresh(p, info.ModTime())
}

// fresh reports whether p, a reservation kept at kept, is still waited for:
// until its box's due time and the slack, never past HandoffMax after it was
// kept, or for the grace when its box gave no due time. One dated after now,
// by a clock stepped back, is not.
func (q *Queue) fresh(p place, kept time.Time) bool {
	now := q.now()
	if now.Before(kept) {
		return false
	}
	until := kept.Add(q.grace)
	if !p.due.IsZero() {
		due := p.due
		if limit := kept.Add(HandoffMax); due.After(limit) {
			due = limit
		}
		until = due.Add(q.slack)
	}
	return now.Before(until)
}

// turn is the repository whose build started last, as its hash; empty when
// none is known or it was not kept. The caller holds the queue's lock.
func (q *Queue) turn() string {
	path, err := q.path(turnFile)
	if err != nil {
		return ""
	}
	data, err := readEntry(filepath.Clean(path))
	if err != nil {
		return ""
	}
	repo := strings.TrimSpace(string(data))
	if len(repo) != 12 || repo == unkeyed {
		return ""
	}
	if _, err := hex.DecodeString(repo); err != nil {
		return ""
	}
	return repo
}

// takeTurn records that a build of repo started. The caller holds the
// queue's lock.
func (q *Queue) takeTurn(repo string) error {
	path, err := q.path(turnFile)
	if err != nil {
		return err
	}
	if err := writeEntry(path, []byte(repo+"\n")); err != nil {
		return fmt.Errorf("queue: record the turn: %w", err)
	}
	return nil
}

// next advances the counter in seq. Past every number and sequence in line
// too, so a lost or reset counter never hands out one already taken.
func (q *Queue) next(seq *slotEntry, places []place) (uint64, error) {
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
	if err := seq.replace([]byte(strconv.FormatUint(n, 10))); err != nil {
		return 0, fmt.Errorf("queue: write the counter: %w", err)
	}
	return n, nil
}

// locked runs fn holding the queue's lock, trying for it until ctx ends or
// the queue's bound runs out, whichever is first.
func (q *Queue) locked(ctx context.Context, fn func(seq *slotEntry) error) error {
	if err := queueDir(q.dir); err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	var salt []byte
	if slots := filepath.Dir(q.dir); sharedDir(slots) {
		s, err := sharedSalt(slots)
		if err != nil {
			return fmt.Errorf("queue: %w", err)
		}
		salt = s
	}
	q.mu.Lock()
	q.salt = salt
	q.mu.Unlock()
	seqPath, err := q.path(seqFile)
	if err != nil {
		return err
	}
	seq, err := openEntry(seqPath, os.O_RDWR|os.O_CREATE, fileMode(q.dir))
	if err != nil {
		return fmt.Errorf("queue: %w", err)
	}
	defer func() { _ = seq.Close() }()
	wait, cancel := context.WithTimeout(ctx, q.lockWait)
	defer cancel()
	for {
		err := tryFlock(seq.File)
		if err == nil {
			break
		}
		if !errors.Is(err, errWouldBlock) {
			return fmt.Errorf("queue: lock: %w", err)
		}
		select {
		case <-wait.Done():
			if ctx.Err() == nil {
				return fmt.Errorf("queue: the queue's lock (%s) was held for over %s: %w",
					seq.Name(), q.lockWait, wait.Err())
			}
			return fmt.Errorf("queue: waiting for the queue's lock: %w", ctx.Err())
		case <-time.After(queueLockPoll):
		}
	}
	defer func() { _ = unflock(seq.File) }()
	return fn(seq)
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
		if !validName(name) {
			continue // not the queue's: never touched
		}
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
			path, err := q.path(name)
			if err != nil {
				return nil, err
			}
			p.sha, p.due = readPlace(path)
			places = append(places, p)
		}
	}
	sort.Slice(places, func(i, j int) bool { return places[i].before(places[j]) })
	return places, nil
}

// removeIfFree removes the file name when nobody holds it and drop says so.
func (q *Queue) removeIfFree(name string, drop func(os.FileInfo) bool) (bool, error) {
	path, err := q.path(name)
	if err != nil {
		return false, err
	}
	held, info, err := q.probe(name)
	if err != nil || held || info == nil || !drop(info) {
		return false, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// Another box user's, in a sticky directory: theirs to remove. It
		// is out of the line all the same.
		if errors.Is(err, fs.ErrPermission) {
			return true, nil
		}
		return false, fmt.Errorf("queue: %w", err)
	}
	return true, nil
}

// probe reports whether a process holds the queue's file name. A file gone
// since the listing is neither held nor there (nil info).
func (q *Queue) probe(name string) (bool, os.FileInfo, error) {
	path, err := q.path(name)
	if err != nil {
		return false, nil, err
	}
	e, err := openEntry(path, os.O_RDONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil, nil
	}
	if errors.Is(err, ErrUnsafeEntry) {
		// Not a place: a link or something else planted under its name.
		// Out of the line, never followed.
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("queue: open %s: %w", path, err)
	}
	f := e.File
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
	err := t.q.locked(ctx, func(*slotEntry) error {
		places, err := t.q.sweep()
		if err != nil {
			return err
		}
		view, err = t.q.view(places, t.me)
		return err
	})
	return view, err
}

// Start leaves the line because the build took a slot, records that its
// repository had its turn, and moves the same repository's reservations to
// the back, in their order. The build stops
// waiting in its place whatever happens: if the queue's lock cannot be had,
// the place is left as a reservation, which holds nobody up.
func (t *Ticket) Start(ctx context.Context) error {
	if t.file == nil {
		return nil
	}
	defer t.release()
	return t.q.locked(ctx, func(seq *slotEntry) error {
		t.remove()
		// The turn is advisory: one not recorded costs a yield, not the
		// line's order, so the reservations still move.
		var turnErr error
		if t.me.keyed() {
			turnErr = t.q.takeTurn(t.me.repo)
		}
		places, err := t.q.sweep()
		if err != nil {
			return err
		}
		for _, p := range places {
			if !p.keyed() || p.repo != t.me.repo {
				continue
			}
			held, info, err := t.q.probe(p.String())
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
			from, err := t.q.path(p.String())
			if err != nil {
				return err
			}
			to, err := t.q.path(moved.String())
			if err != nil {
				return err
			}
			if err := os.Rename(from, to); err != nil && !errors.Is(err, fs.ErrPermission) {
				return fmt.Errorf("queue: %w", err)
			}
		}
		return turnErr
	})
}

// Keep stops waiting and leaves a reservation, dated now so its TTL runs
// from the last time anybody waited in it. A place that is not keyed is
// given up instead. It stops waiting even when the queue's lock cannot be
// had: then the place keeps its old date.
func (t *Ticket) Keep() error {
	if t.file == nil {
		return nil
	}
	if !t.me.keyed() {
		return t.Leave()
	}
	defer t.release()
	return t.q.locked(context.Background(), func(*slotEntry) error {
		path, err := t.q.path(t.me.String())
		if err != nil {
			return err
		}
		if e, err := openEntry(path, os.O_RDWR, 0); err == nil {
			_ = e.touch(t.q.now())
			_ = e.Close()
		}
		return nil
	})
}

// Leave gives the place up. Safe to call twice, and after Start or Keep:
// then the place is no longer this ticket's to give. It stops waiting even
// when the queue's lock cannot be had: then a keyed place is left as a
// reservation and any other is swept as its owner's.
func (t *Ticket) Leave() error {
	if t.file == nil {
		return nil
	}
	defer t.release()
	return t.q.locked(context.Background(), func(*slotEntry) error {
		t.remove()
		return nil
	})
}

// remove takes the place out of the line and stops holding it. The caller
// holds the queue's lock.
func (t *Ticket) remove() {
	if path, err := t.q.path(t.me.String()); err == nil {
		_ = os.Remove(path)
	}
	t.release()
}

func (t *Ticket) release() {
	if t.file == nil {
		return
	}
	_ = unflock(t.file)
	_ = t.file.Close()
	t.file = nil
}
