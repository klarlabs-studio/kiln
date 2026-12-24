package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// stubUserLock stands in for the user's run lock: busy answers err, else it
// is taken and its release recorded.
func stubUserLock(t *testing.T, events *[]string, busy error) {
	t.Helper()
	saved := takeUserLock
	takeUserLock = func(dir, _ string) (func(), error) {
		if busy != nil {
			return nil, busy
		}
		*events = append(*events, "user take")
		return func() {
			// The repository lock is free again by the time the user lock
			// is given back.
			l, err := lock.TryAcquire(lock.PathFor(dir), "probe")
			if err == nil {
				_ = l.Release()
				*events = append(*events, "user release, repository free")
				return
			}
			*events = append(*events, "user release, repository still held")
		}, nil
	}
	t.Cleanup(func() { takeUserLock = saved })
}

var errTurn = fmt.Errorf("%w: it is /boxes/b's turn, waiting since 2026-12-24T05:00:00Z", ports.ErrUserBusy)

// The user's run lock is the outermost: taken before the repository lock,
// held while the work runs, given back after it.
func TestTheUserLockIsTakenBeforeTheRepositoryLockAndGivenBackAfter(t *testing.T) {
	dir := t.TempDir()
	var events []string
	stubUserLock(t, &events, nil)

	err := withRepoLock(dir, "kiln watch", func(fmt.Stringer) error { t.Fatal("busy"); return nil }, func() error {
		_, err := lock.TryAcquire(lock.PathFor(dir), "probe")
		if !errors.Is(err, lock.ErrBusy) {
			t.Error("the work ran without the repository lock")
		}
		events = append(events, "work")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"user take", "work", "user release, repository free"}; !slices.Equal(events, want) {
		t.Errorf("events %v, want %v", events, want)
	}
}

// A busy user lock is the caller's busy: the work does not run, and the
// repository lock is never touched.
func TestABusyUserLockIsTheCallersBusyAndTouchesNothing(t *testing.T) {
	dir := t.TempDir()
	var events []string
	stubUserLock(t, &events, errTurn)
	var told string
	err := withRepoLock(dir, "kiln watch", func(h fmt.Stringer) error { told = h.String(); return nil }, func() error {
		t.Error("the work ran while the user lock was busy")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(told, "/boxes/b's turn") {
		t.Errorf("onBusy was told %q, want whose turn it is", told)
	}
	if _, err := os.Stat(lock.PathFor(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the repository lock was touched: %v", err)
	}
}

// kiln run refuses on a busy user, as on a busy repository, saying why.
func TestABusyUserRefusesARun(t *testing.T) {
	repoWith(t, "")
	var events []string
	stubUserLock(t, &events, errTurn)

	out, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--quiet")
	if code != ExitBusy {
		t.Errorf("code = %d, want %d\n%s%s", code, ExitBusy, out, errOut)
	}
	if !strings.Contains(errOut, "/boxes/b's turn") {
		t.Errorf("stderr should say whose turn it is: %q", errOut)
	}
}

// A box's tick on a busy user is no failure: it says so and exits, keeping
// its turn for the next tick. It fetches nothing.
func TestABusyUserIsNotAWatchFailure(t *testing.T) {
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	local := upstream.Clone(t)
	t.Setenv("KILN_REMOTE_URL", upstream.Dir)
	t.Chdir(local.Dir)
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "KILN_DB", "KILN_DIR"} {
		t.Setenv(k, "")
	}
	t.Setenv("KILN_LOG_LEVEL", "fatal")
	t.Setenv("KILN_WARDEN", fakeBin(t, "warden-pass", passingWarden))
	var events []string
	stubUserLock(t, &events, errTurn)
	upstream.Commit("second", "app.txt", "two\n")

	out, _, code := capture(t, "watch", "--once")
	if code != ExitOK {
		t.Errorf("code = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, "busy") || !strings.Contains(out, "/boxes/b's turn") {
		t.Errorf("output should say it is busy and whose turn it is:\n%s", out)
	}
	if head := local.Git("rev-parse", "origin/main"); strings.TrimSpace(head) == strings.TrimSpace(upstream.Git("rev-parse", "HEAD")) {
		t.Error("the tick fetched while the user lock was busy")
	}
}

// With the mark and no lock file of root's, a run fails: it never runs
// without the lock.
func TestASharedUserWithoutRootsLockFileFailsTheRun(t *testing.T) {
	path, err := lock.ForThisUser()
	if err != nil {
		t.Skip(err)
	}
	if _, err := os.Lstat(path.Path); err == nil {
		t.Skipf("%s exists on this machine", path.Path)
	}
	repoWith(t, "")
	t.Setenv("KILN_SHARED_USER", "1")

	out, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--quiet")
	if code != ExitConfig {
		t.Errorf("code = %d, want %d\n%s%s", code, ExitConfig, out, errOut)
	}
	if !strings.Contains(errOut, "not root's alone") {
		t.Errorf("stderr should say the lock file is missing: %q", errOut)
	}
}

// Only the user's marked boxes hold turns: their directories come from
// root's units, the user's own units marked KILN_SHARED_USER=1.
func TestTheTurnsAreTheMarkedBoxesOfTheUser(t *testing.T) {
	system := t.TempDir()
	prev := boxSystemUnitDirs
	boxSystemUnitDirs = []string{system}
	t.Cleanup(func() { boxSystemUnitDirs = prev })
	for box, mark := range map[string]string{"a": "1", "b": "1", "c": ""} {
		writeUnit(t, filepath.Join(system, boxLabelPrefix+box+".plist"),
			sharedPlist("/Users/_kiln-sign/boxes/"+box, mark))
	}
	got := markedBoxDirs("_kiln-sign")
	slices.Sort(got)
	if want := []string{"/Users/_kiln-sign/boxes/a", "/Users/_kiln-sign/boxes/b"}; !slices.Equal(got, want) {
		t.Errorf("turns for %v, want the marked boxes %v", got, want)
	}
	if got := markedBoxDirs("_kiln-other"); len(got) != 0 {
		t.Errorf("another user's turns: %v", got)
	}
}
