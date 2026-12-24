//go:build unix

package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// sharedLock is a user run lock as root lays it out, with the test's own
// uid standing in for root's: the lock file in a directory nobody else can
// write, the holder record and the turns in the user's home.
func sharedLock(t *testing.T) (*UserRunLock, *clock) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "locks")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "_kiln-sign.lock")
	if err := os.WriteFile(path, nil, 0o444); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	c := &clock{now: time.Unix(1_000_000, 0)}
	return &UserRunLock{
		Path: path, Home: home, Owner: os.Getuid(), top: base, Every: 10 * time.Minute, Now: c.Now,
		Boxes: func() []string {
			return []string{"/boxes/a", "/boxes/b", "/boxes/c", "/boxes/d", "/boxes/e", "/boxes/x"}
		},
	}, c
}

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

// One run of the user at a time: a second is told it is busy and who holds
// it, and takes the lock once the first gives it back. The lock file is
// only read: it is mode 0444 here, and root's in real life.
func TestTheUserRunLockAdmitsOneRunAndNamesTheHolder(t *testing.T) {
	u, _ := sharedLock(t)
	first, err := u.Acquire("/boxes/vorhut", "kiln watch /boxes/vorhut")
	if err != nil {
		t.Fatal(err)
	}
	_, err = u.Acquire("/boxes/senat-os", "kiln watch /boxes/senat-os")
	if !errors.Is(err, ports.ErrUserBusy) {
		t.Fatalf("second run: err = %v, want ErrUserBusy", err)
	}
	if want := fmt.Sprintf("pid %d (kiln watch /boxes/vorhut)", os.Getpid()); !strings.Contains(err.Error(), want) {
		t.Errorf("second run: err = %v, want it to name %q", err, want)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	next, err := u.Acquire("/boxes/senat-os", "kiln watch /boxes/senat-os")
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	_ = next.Release()
}

// The process knows whether it holds the lock: the sweeper asks.
func TestTheProcessKnowsWhetherItHoldsTheUserRunLock(t *testing.T) {
	u, _ := sharedLock(t)
	if UserLockHeld() {
		t.Fatal("held before it was taken")
	}
	h, err := u.Acquire("/boxes/a", "kiln watch")
	if err != nil {
		t.Fatal(err)
	}
	if !UserLockHeld() {
		t.Error("not held while held")
	}
	_ = h.Release()
	_ = h.Release()
	if UserLockHeld() {
		t.Error("held after the release")
	}
}

// A lock file the group could delete or replace is no lock: missing,
// writable by group or others, a symlink, in a directory they can write or
// reached through a symlink. Each fails the run; none is a busy user.
func TestAUserRunLockTheGroupCouldReplaceIsRefused(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, u *UserRunLock){
		"missing": func(t *testing.T, u *UserRunLock) { must(t, os.Remove(u.Path)) },
		"group-writable file": func(t *testing.T, u *UserRunLock) {
			must(t, os.Chmod(u.Path, 0o664))
		},
		"world-writable file": func(t *testing.T, u *UserRunLock) {
			must(t, os.Chmod(u.Path, 0o646))
		},
		"writable directory": func(t *testing.T, u *UserRunLock) {
			must(t, os.Chmod(filepath.Dir(u.Path), 0o777))
		},
		"a symlink": func(t *testing.T, u *UserRunLock) {
			real := u.Path + ".real"
			must(t, os.Rename(u.Path, real))
			must(t, os.Symlink(real, u.Path))
		},
		"a symlinked directory": func(t *testing.T, u *UserRunLock) {
			dir := filepath.Dir(u.Path)
			real := dir + ".real"
			must(t, os.Rename(dir, real))
			must(t, os.Symlink(real, dir))
		},
		"another owner": func(t *testing.T, u *UserRunLock) { u.Owner = os.Getuid() + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			u, _ := sharedLock(t)
			spoil(t, u)
			// Doctor asks the check alone, without opening the file.
			if err := checkRootOwnedUpTo(u.Path, u.Owner, u.top); !errors.Is(err, ErrUnsafeUserLock) {
				t.Errorf("the check alone = %v, want ErrUnsafeUserLock", err)
			}
			h, err := u.Acquire("/boxes/a", "kiln watch")
			if err == nil {
				_ = h.Release()
				t.Fatal("took a lock the group could replace")
			}
			if !errors.Is(err, ErrUnsafeUserLock) || errors.Is(err, ports.ErrUserBusy) {
				t.Errorf("err = %v, want ErrUnsafeUserLock and no busy user", err)
			}
		})
	}
}

// A box that found the lock busy keeps its turn: once it has been sent away
// three times in a row, a free lock is its, and a later box is told whose
// turn it is. Until then a free lock goes to whoever asks. A turn not asked
// for again within three of its box's ticks lapses.
func TestABusyLockKeepsTheWaitingBoxsTurn(t *testing.T) {
	u, c := sharedLock(t)
	busy := func(key string) {
		t.Helper()
		c.now = c.now.Add(time.Second) // one ask after another, never at once
		if _, err := u.Acquire(key, "kiln watch "+key); !errors.Is(err, ports.ErrUserBusy) {
			t.Fatalf("%s: err = %v, want busy", key, err)
		}
	}
	a, err := u.Acquire("/boxes/a", "kiln watch /boxes/a")
	if err != nil {
		t.Fatal(err)
	}
	busy("/boxes/b")
	busy("/boxes/c")
	busy("/boxes/b")
	_ = a.Release()

	// b was sent away twice: no reservation yet, the free lock goes to c.
	cl, err := u.Acquire("/boxes/c", "kiln watch /boxes/c")
	if err != nil {
		t.Fatalf("c, with b sent away only twice: %v", err)
	}
	busy("/boxes/b")
	_ = cl.Release()

	// Three times: the free lock is b's.
	c.now = c.now.Add(time.Minute)
	_, err = u.Acquire("/boxes/e", "kiln watch /boxes/e")
	if !errors.Is(err, ports.ErrUserBusy) || !strings.Contains(err.Error(), "/boxes/b") {
		t.Fatalf("e, with b sent away three times: err = %v, want busy naming b's turn", err)
	}
	b, err := u.Acquire("/boxes/b", "kiln watch /boxes/b")
	if err != nil {
		t.Fatalf("b, its turn: %v", err)
	}
	_ = b.Release()
	// b's run reset its count: the lock is free for whoever asks.
	el, err := u.Acquire("/boxes/e", "kiln watch /boxes/e")
	if err != nil {
		t.Fatalf("e, after b's turn: %v", err)
	}
	_ = el.Release()

	// d is sent away three times, then never comes back: two of its ticks
	// later its turn still holds, three ticks later it lapses.
	x, _ := u.Acquire("/boxes/x", "kiln watch /boxes/x")
	for range 3 {
		busy("/boxes/d")
	}
	_ = x.Release()
	c.now = c.now.Add(2 * u.Every)
	busy("/boxes/e")
	c.now = c.now.Add(u.Every + time.Minute)
	ok, err := u.Acquire("/boxes/e", "kiln watch /boxes/e")
	if err != nil {
		t.Fatalf("e, after d's turn lapsed: %v", err)
	}
	_ = ok.Release()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A turn is only ever a box's: a ticket dated in the future, by its start or
// by its last ask, or naming a directory that is no marked box of the user,
// holds nobody up.
func TestOnlyABoxsHonestTicketHoldsATurn(t *testing.T) {
	for name, forge := range map[string]func(t *testing.T, path string, now time.Time){
		"asked in the future": func(t *testing.T, path string, now time.Time) {
			must(t, os.WriteFile(path, []byte("since="+now.Add(-time.Hour).UTC().Format(time.RFC3339)+"\nkey=/boxes/b\nevery=10m0s\nasks=9\n"), 0o600))
			must(t, os.Chtimes(path, now.Add(24*time.Hour), now.Add(24*time.Hour)))
		},
		"waiting since the future": func(t *testing.T, path string, now time.Time) {
			must(t, os.WriteFile(path, []byte("since="+now.Add(time.Hour).UTC().Format(time.RFC3339)+"\nkey=/boxes/b\nevery=10m0s\nasks=9\n"), 0o600))
			must(t, os.Chtimes(path, now, now))
		},
		"no box of the user": func(t *testing.T, path string, now time.Time) {
			must(t, os.WriteFile(path, []byte("since="+now.Add(-time.Hour).UTC().Format(time.RFC3339)+"\nkey=/boxes/made-up\nevery=10m0s\nasks=9\n"), 0o600))
			must(t, os.Chtimes(path, now, now))
		},
	} {
		t.Run(name, func(t *testing.T) {
			u, c := sharedLock(t)
			dir := filepath.Join(u.Home, ".kiln", "turns")
			must(t, os.MkdirAll(dir, 0o700))
			forge(t, filepath.Join(dir, "forged"), c.now)
			h, err := u.Acquire("/boxes/a", "kiln watch /boxes/a")
			if err != nil {
				t.Fatalf("a forged ticket held the free lock: %v", err)
			}
			_ = h.Release()
		})
	}
}

// However long a ticket says its box's tick is, kiln keeps a turn an hour
// at most.
func TestATurnLapsesWithinTheHourWhateverItsTicketSays(t *testing.T) {
	u, c := sharedLock(t)
	dir := filepath.Join(u.Home, ".kiln", "turns")
	must(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "slow")
	must(t, os.WriteFile(path, []byte("since="+c.now.UTC().Format(time.RFC3339)+"\nkey=/boxes/b\nevery=24h0m0s\nasks=9\n"), 0o600))
	must(t, os.Chtimes(path, c.now, c.now))
	c.now = c.now.Add(MaxTurnGrace + time.Minute)
	h, err := u.Acquire("/boxes/a", "kiln watch /boxes/a")
	if err != nil {
		t.Fatalf("a turn outlived the hour: %v", err)
	}
	_ = h.Release()
}

// The real lock is checked up to /: a world-writable directory anywhere above
// it refuses, as Linux's /tmp does above a test's temporary directory.
func TestTheRealCheckGoesUpToTheRoot(t *testing.T) {
	u, _ := sharedLock(t)
	parent := filepath.Dir(u.top)
	info, err := os.Lstat(parent)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o022 == 0 {
		// Make an ancestor others can write, inside the test's own tree.
		top := filepath.Join(u.top, "open")
		must(t, os.Mkdir(top, 0o755))
		must(t, os.Chmod(top, 0o777))
		dir := filepath.Join(top, "locks")
		must(t, os.Mkdir(dir, 0o755))
		path := filepath.Join(dir, "x.lock")
		must(t, os.WriteFile(path, nil, 0o444))
		if err := checkRootOwnedUpTo(path, u.Owner, u.top); !errors.Is(err, ErrUnsafeUserLock) {
			t.Errorf("a writable ancestor below the top was accepted: %v", err)
		}
		return
	}
	if err := CheckRootOwned(u.Path, u.Owner); !errors.Is(err, ErrUnsafeUserLock) {
		t.Errorf("a writable ancestor above the test's directory was accepted: %v", err)
	}
}
