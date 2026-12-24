package lock

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// ErrUnsafeUserLock reports a user run lock file the box's user, or anyone
// but root, could delete or replace: then it serialises nothing, and the run
// fails rather than going on without it.
var ErrUnsafeUserLock = errors.New("the user's run lock file is not root's alone")

// UserRunLock is the run lock of a user several boxes run as (ADR 0017
// amendment 1). Every run of the user holds it from before the repository
// lock until it ends, so no two runs of the group overlap: one box's sweep
// never stops a sibling's work, and no process of a run without secrets is
// alive while a trusted run of the group works.
//
// The lock is a flock on a file root made, in a directory only root can
// write (SharedUserLockPath): the box user opens it read-only, which is all
// flock needs, and can neither delete nor replace it. The kernel drops the
// lock when its holder ends, however it ends. Who holds it is recorded
// beside, in the user's home, for the message only.
type UserRunLock struct {
	// Path is root's lock file.
	Path string
	// User is the user whose lock it is.
	User string
	// Home is the user's home: the holder record and the turns live in
	// its .kiln directory.
	Home string
	// Owner is the uid that must own Path and every directory above it:
	// root's, 0. A test sets its own.
	Owner int
	// top is the directory the check of Path's directories stops at: "",
	// the real lock's, is /. A test stops at its own temporary directory,
	// whose ancestors (Linux's /tmp) anyone may write.
	top string
	// Now is the clock turns are dated by. Nil is the machine's.
	Now func() time.Time
	// Every is this box's tick (KILN_TICK_EVERY), written in its ticket: a
	// turn lapses three ticks after the box last asked, never later than
	// MaxTurnGrace. Zero: unknown, MaxTurnGrace.
	Every time.Duration
	// Boxes are the directories of the user's marked units, read from
	// root's units: only they hold turns. Nil holds none.
	Boxes func() []string
}

// MaxTurnGrace bounds how long a box keeps its turn without asking again,
// whatever its ticket says.
const MaxTurnGrace = time.Hour

// turnTicks is how many of its own ticks a box keeps its turn for.
const turnTicks = 3

// reserveAfterAsks is how many times in a row a box must have been sent
// away before its turn reserves the free lock. Until then a free lock goes
// to whoever asks, so it is not left idle waiting for the first box in line
// to tick again; from then on the box's wait is bounded at three of its
// ticks and a run. A variable so a test can compare it with strict turns
// (zero: a turn reserves from the first ask).
var reserveAfterAsks = 3

// maxAsks bounds the count a ticket keeps.
const maxAsks = 100

// SharedUserLockPath is root's run lock file for user on this system.
func SharedUserLockPath(user string) string {
	return SharedUserLockPathFor(runtime.GOOS, user)
}

// SharedUserLockPathFor is root's run lock file for user on goos.
func SharedUserLockPathFor(goos, user string) string {
	dir := "/var/lib/kiln/locks"
	if goos == "darwin" {
		dir = "/Library/Application Support/kiln/locks"
	}
	return filepath.Join(dir, user+".lock")
}

// userHeld counts the user run locks this process holds.
var userHeld atomic.Int32

// UserLockHeld reports whether this process holds the user's run lock. The
// process sweeper asks before it sweeps on a shared user.
func UserLockHeld() bool { return userHeld.Load() > 0 }

// UserHeld is a held user run lock.
type UserHeld struct {
	file   *os.File
	holder string
}

// Acquire takes the lock without waiting, for the box at key (its
// directory). A lock another run holds, or a free one while a box that
// asked earlier still waits for its turn, is ports.ErrUserBusy naming the
// holder or that box; this box's turn is kept until it asks again. A lock
// file that is not root's alone is ErrUnsafeUserLock.
func (u *UserRunLock) Acquire(key, command string) (*UserHeld, error) {
	if err := checkRootOwnedUpTo(u.Path, u.Owner, u.top); err != nil {
		return nil, err
	}
	turns := filepath.Join(u.Home, ".kiln", "turns")
	if first, since, ok := u.firstTurn(turns, key); ok {
		u.keepTurn(turns, key)
		return nil, fmt.Errorf("%w: it is %s's turn, waiting since %s", ports.ErrUserBusy, first, since.UTC().Format(time.RFC3339))
	}
	f, err := openRootOwned(u.Path, u.Owner)
	if err != nil {
		return nil, err
	}
	holder := filepath.Join(u.Home, ".kiln", "user.lock.holder")
	switch err := tryFlock(f); {
	case errors.Is(err, errWouldBlock):
		_ = f.Close()
		u.keepTurn(turns, key)
		return nil, fmt.Errorf("%w: %s", ports.ErrUserBusy, ReadHolder(holder))
	case err != nil:
		_ = f.Close()
		return nil, fmt.Errorf("user run lock %s: %w", u.Path, err)
	}
	userHeld.Add(1)
	_ = os.Remove(turnPath(turns, key))
	writeUserHolder(holder, command)
	return &UserHeld{file: f, holder: holder}, nil
}

// Release gives the lock back. Safe to call twice.
func (h *UserHeld) Release() error {
	if h == nil || h.file == nil {
		return nil
	}
	f := h.file
	h.file = nil
	_ = os.WriteFile(h.holder, nil, 0o600)
	userHeld.Add(-1)
	err := unflock(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// CheckRootOwned refuses a lock file anyone but owner could delete,
// replace or write: the file, and every directory from its own up to /, must
// be owner's (root's directories above it count too), not writable by group
// or others, and no symlink.
func CheckRootOwned(path string, owner int) error {
	return checkRootOwnedUpTo(path, owner, "")
}

// checkRootOwnedUpTo is CheckRootOwned, its walk up stopping at top ("" is
// /).
func checkRootOwnedUpTo(path string, owner int, top string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: %s: %w (root makes it when a box moves onto a shared user)", ErrUnsafeUserLock, path, err)
	}
	if !info.Mode().IsRegular() || !ownedBy(info, owner, false) || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w: %s must be a plain file of root's, mode 0644 or stricter", ErrUnsafeUserLock, path)
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrUnsafeUserLock, dir, err)
		}
		if !info.IsDir() || !ownedBy(info, owner, true) || info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%w: %s must be a directory of root's that nobody else can write, not a symlink",
				ErrUnsafeUserLock, dir)
		}
		if dir == filepath.Dir(dir) || (top != "" && dir == filepath.Clean(top)) {
			return nil
		}
	}
}

// openRootOwned opens the checked file read-only, without following a
// link, and makes sure it is still the file checked.
func openRootOwned(path string, owner int) (*os.File, error) {
	e, err := openEntry(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: open %s: %w", ErrUnsafeUserLock, path, err)
	}
	info, err := e.Stat()
	if err != nil || !ownedBy(info, owner, false) || info.Mode().Perm()&0o022 != 0 {
		_ = e.Close()
		return nil, fmt.Errorf("%w: %s changed while it was opened", ErrUnsafeUserLock, path)
	}
	return e.File, nil
}

// firstTurn is the box that has waited longest for the lock, other than
// key, if it still holds its turn. A ticket counts only when it names a
// marked box of the user, is dated no later than now (its start and its
// last ask, the file's modification time), and was asked again within its
// grace.
func (u *UserRunLock) firstTurn(dir, key string) (string, time.Time, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", time.Time{}, false
	}
	boxes := u.boxes()
	now := u.now()
	var first string
	var since time.Time
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.ModTime().After(now) {
			continue
		}
		t, ok := readTurn(filepath.Join(dir, e.Name()))
		if !ok || t.key == key || !boxes[t.key] || t.since.After(now) || now.Sub(info.ModTime()) > t.grace() ||
			t.asks < reserveAfterAsks {
			continue
		}
		if first == "" || t.since.Before(since) {
			first, since = t.key, t.since
		}
	}
	if first == "" {
		return "", time.Time{}, false
	}
	if mine, ok := readTurn(turnPath(dir, key)); ok && mine.key == key && !mine.since.After(since) {
		return "", time.Time{}, false
	}
	return first, since, true
}

// keepTurn records that key asked now, keeping the time it first asked.
// A ticket for a directory that is no marked box is ignored when read.
// Best effort: a turn not kept only costs the box its age.
func (u *UserRunLock) keepTurn(dir, key string) {
	path := turnPath(dir, key)
	now := u.now()
	t, ok := readTurn(path)
	if !ok || t.key != key {
		t = turn{key: key, since: now}
	}
	t.every, t.asks = u.Every, min(t.asks+1, maxAsks)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	body := fmt.Sprintf("since=%s\nkey=%s\nevery=%s\nasks=%d\n", t.since.UTC().Format(time.RFC3339), key, t.every, t.asks)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		return
	}
	_ = os.Chtimes(path, now, now)
}

// boxes is the set of the user's marked boxes.
func (u *UserRunLock) boxes() map[string]bool {
	set := map[string]bool{}
	if u.Boxes == nil {
		return set
	}
	for _, b := range u.Boxes() {
		set[filepath.Clean(b)] = true
	}
	return set
}

func (u *UserRunLock) now() time.Time {
	if u.Now == nil {
		return time.Now()
	}
	return u.Now()
}

func turnPath(dir, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(dir, hex.EncodeToString(sum[:8]))
}

// turn is what a ticket says: the box, since when it waits, its tick, and
// how many times in a row it was sent away.
type turn struct {
	key   string
	since time.Time
	every time.Duration
	asks  int
}

// grace is how long the turn holds without the box asking again: three of
// its ticks, bounded by MaxTurnGrace.
func (t turn) grace() time.Duration {
	if t.every <= 0 || t.every > MaxTurnGrace/turnTicks {
		return MaxTurnGrace
	}
	return turnTicks * t.every
}

func readTurn(path string) (turn, bool) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return turn{}, false
	}
	var t turn
	for line := range strings.SplitSeq(string(data), "\n") {
		k, v, _ := strings.Cut(line, "=")
		switch k {
		case "key":
			t.key = v
		case "since":
			t.since, _ = time.Parse(time.RFC3339, v)
		case "every":
			t.every, _ = time.ParseDuration(v)
		case "asks":
			t.asks, _ = strconv.Atoi(v)
		}
	}
	return t, t.key != "" && !t.since.IsZero()
}

// writeUserHolder records who holds the lock, for the message a busy run
// prints. Best effort.
func writeUserHolder(path, command string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	body := fmt.Sprintf("pid=%d\nsince=%s\ncommand=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339), command)
	_ = os.WriteFile(path, []byte(body), 0o600)
}

// ownedBy: info belongs to owner, or for a directory above the lock's own,
// to root.
func ownedBy(info fs.FileInfo, owner int, rootToo bool) bool {
	uid, ok := fileUID(info)
	return ok && (uid == owner || (rootToo && uid == 0))
}

// ForThisUser is the run lock of the user kiln runs as: root's file for
// that user, the holder record and turns in its home.
func ForThisUser() (*UserRunLock, error) {
	me, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("KILN_SHARED_USER=1 needs the user's name for its run lock: %w", err)
	}
	home, err := os.UserHomeDir()
	if err == nil && !filepath.IsAbs(home) {
		err = errors.New("HOME is not an absolute path")
	}
	if err != nil {
		return nil, fmt.Errorf("KILN_SHARED_USER=1 needs the user's home for its run lock: %w", err)
	}
	return &UserRunLock{Path: SharedUserLockPath(me.Username), Home: home, User: me.Username}, nil
}
