package gocache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"golang.org/x/sys/unix"
)

// boxes is a base claimed by kiln with three boxes' caches under it, each
// trusted and untrusted, and the trimmer of the first box.
func boxes(t *testing.T) (base string, dirs []string, tr *Trimmer) {
	t.Helper()
	base = claimed(t)
	for _, clone := range []string{"/srv/a", "/srv/b", "/srv/c"} {
		d := BoxDir(base, clone)
		for _, c := range []string{d, UntrustedDir(d)} {
			if err := Claim(c); err != nil {
				t.Fatal(err)
			}
		}
		dirs = append(dirs, d)
	}
	tr = trimmer(dirs[0], 0)
	tr.FreeSpace = func(string) (int64, error) { return 1 << 40, nil }
	return base, dirs, tr
}

// #367: the total cap counts every cache kiln claimed under one base, every
// box's trusted and untrusted one, and evicts the oldest entries across all
// of them; nothing under an hour old goes.
func TestTheTotalCapEvictsTheOldestAcrossAllCaches(t *testing.T) {
	_, dirs, tr := boxes(t)
	tr.TotalMaxSize = 1000
	oldest := writeEntry(t, UntrustedDir(dirs[2]), "00", "a-d", 400, now.Add(-5*time.Hour))
	older := writeEntry(t, dirs[1], "01", "b-d", 400, now.Add(-4*time.Hour))
	mine := writeEntry(t, dirs[0], "02", "c-d", 400, now.Add(-3*time.Hour))
	young := writeEntry(t, dirs[1], "03", "d-d", 400, now.Add(-30*time.Minute))

	res, err := tr.Trim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if exists(oldest) || exists(older) {
		t.Error("the oldest entries across the caches were kept")
	}
	if !exists(mine) || !exists(young) {
		t.Error("an entry was removed past the cap, or one under an hour old")
	}
	if res.TotalCap != 800 {
		t.Errorf("TotalCap freed %d, want 800", res.TotalCap)
	}
}

// Below the free-space floor, trimming goes on under the cap, oldest first,
// and stops as soon as the floor is met.
func TestLittleFreeSpaceTrimsBelowTheCapUntilTheFloorIsMet(t *testing.T) {
	_, dirs, tr := boxes(t)
	tr.TotalMaxSize, tr.MinFree = 1<<30, 1000
	a := writeEntry(t, dirs[1], "00", "a-d", 400, now.Add(-5*time.Hour))
	b := writeEntry(t, dirs[2], "01", "b-d", 400, now.Add(-4*time.Hour))
	c := writeEntry(t, dirs[0], "02", "c-d", 400, now.Add(-3*time.Hour))
	// The volume: 300 free, and whatever of the three is gone.
	tr.FreeSpace = func(string) (int64, error) {
		free := int64(300)
		for _, p := range []string{a, b, c} {
			if !exists(p) {
				free += 400
			}
		}
		return free, nil
	}

	res, err := tr.Trim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if exists(a) || exists(b) || !exists(c) {
		t.Errorf("kept a %v, b %v, c %v: want the two oldest gone and the floor met there", exists(a), exists(b), exists(c))
	}
	if res.FreeSpace != 800 || res.FloorMissed {
		t.Errorf("FreeSpace freed %d, floor missed %v; want 800, met", res.FreeSpace, res.FloorMissed)
	}
}

// When only entries under an hour are left and the floor is still missed,
// the result says so: the space is somewhere else.
func TestAFloorOnlyYoungEntriesCouldMeetIsReportedMissed(t *testing.T) {
	_, dirs, tr := boxes(t)
	tr.MinFree = 1 << 30
	tr.FreeSpace = func(string) (int64, error) { return 100, nil }
	young := writeEntry(t, dirs[1], "00", "a-d", 400, now.Add(-10*time.Minute))

	res, err := tr.Trim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !exists(young) || !res.FloorMissed {
		t.Errorf("young kept %v, floor missed %v: want kept and missed", exists(young), res.FloorMissed)
	}
}

// One box trims the base at a time; another tick skips the base pass
// rather than waiting, and still trims its own cache.
func TestAHeldBaseLockSkipsTheBasePass(t *testing.T) {
	base, dirs, tr := boxes(t)
	tr.TotalMaxSize = 100
	other := writeEntry(t, dirs[1], "00", "a-d", 400, now.Add(-5*time.Hour))
	release, err := lockBase(base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	res, err := tr.Trim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !exists(other) || !strings.Contains(res.Skipped, "another") {
		t.Errorf("other kept %v, skipped %q: want the base pass skipped, saying why", exists(other), res.Skipped)
	}
}

// A recent stamp skips the base pass; a stamp from the future, or one that
// cannot be read, never switches trimming off.
func TestTheStampSpacesBasePassesButNeverStopsThem(t *testing.T) {
	for name, stamp := range map[string]func(path string){
		"recent": func(p string) { touch(t, p, now.Add(-2*time.Minute)) },
		"future": func(p string) { touch(t, p, now.Add(48*time.Hour)) },
		"unreadable": func(p string) {
			if err := os.Symlink(p, p); err != nil { // a loop: stat fails
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			base, dirs, tr := boxes(t)
			tr.TotalMaxSize = 100
			stamp(filepath.Join(base, stampFile))
			old := writeEntry(t, dirs[1], "00", "a-d", 400, now.Add(-5*time.Hour))

			if _, err := tr.Trim(t.Context()); err != nil {
				t.Fatal(err)
			}
			if want := name != "recent"; exists(old) == want {
				t.Errorf("old entry kept %v: want the base pass to run %v", exists(old), want)
			}
		})
	}
}

// Only caches kiln claimed under its own base count: an unclaimed directory
// beside them is not touched.
func TestTheBasePassTouchesOnlyClaimedCaches(t *testing.T) {
	base, _, tr := boxes(t)
	tr.TotalMaxSize = 1
	stranger := writeEntry(t, filepath.Join(base, "not-kiln"), "00", "a-d", 400, now.Add(-5*time.Hour))
	if _, err := tr.Trim(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !exists(stranger) {
		t.Error("an unclaimed directory under the base was trimmed")
	}
}

func touch(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// BaseUsage is what doctor shows: the total of every claimed cache under
// the base, and how many there are.
func TestBaseUsageCountsEveryClaimedCache(t *testing.T) {
	base, dirs, _ := boxes(t)
	writeEntry(t, dirs[0], "00", "a-d", 100, now)
	writeEntry(t, UntrustedDir(dirs[2]), "01", "b-d", 300, now)
	writeEntry(t, filepath.Join(base, "not-kiln"), "00", "c-d", 1000, now)
	total, caches, err := BaseUsage(t.Context(), base)
	if err != nil || total != 400 || caches != 6 {
		t.Errorf("BaseUsage = %d, %d caches, %v; want 400 in 6", total, caches, err)
	}
}

// #367 review (1): the base is writable by untrusted runs of the same user.
// A named pipe at the stamp must not block the tick, a link there must not
// get its target written, a dangling link at the lock must not create a
// file elsewhere. A wrong type is said, and the pass runs anyway.
func TestPlantedStampAndLockDoNotBlockOrWriteElsewhere(t *testing.T) {
	for name, plant := range map[string]func(t *testing.T, base, outside string){
		"pipe at the stamp": func(t *testing.T, base, _ string) {
			if err := unix.Mkfifo(filepath.Join(base, stampFile), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"link at the stamp": func(t *testing.T, base, outside string) {
			if err := os.Symlink(outside, filepath.Join(base, stampFile)); err != nil {
				t.Fatal(err)
			}
		},
		"dangling link at the lock": func(t *testing.T, base, outside string) {
			if err := os.Symlink(outside+".made", filepath.Join(base, lockFile)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			base, dirs, tr := boxes(t)
			tr.TotalMaxSize = 100
			outside := filepath.Join(t.TempDir(), "victim")
			if err := os.WriteFile(outside, []byte("keep me"), 0o600); err != nil {
				t.Fatal(err)
			}
			plant(t, base, outside)
			old := writeEntry(t, dirs[1], "00", "a-d", 400, now.Add(-5*time.Hour))

			done := make(chan ports.CacheTrimResult, 1)
			go func() { res, _ := tr.Trim(t.Context()); done <- res }()
			var res ports.CacheTrimResult
			select {
			case res = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the trim blocked on the planted file")
			}
			if exists(old) {
				t.Error("the pass did not run")
			}
			if len(res.Notes) == 0 {
				t.Error("the wrong type is not said")
			}
			if got, _ := os.ReadFile(outside); string(got) != "keep me" {
				t.Errorf("the file outside the base was written: %q", got)
			}
			if exists(outside + ".made") {
				t.Error("a file was created outside the base")
			}
		})
	}
}

// (2) A shard swapped for a link between the scan and the removal cannot
// send the removal outside the cache.
func TestASwappedShardCannotRedirectTheRemoval(t *testing.T) {
	for _, pass := range []string{"per cache", "base"} {
		t.Run(pass, func(t *testing.T) {
			_, dirs, tr := boxes(t)
			if pass == "per cache" {
				tr.MaxSize = 100
			} else {
				tr.TotalMaxSize = 100
				tr.Dir = dirs[0]
			}
			cache := dirs[0]
			if pass == "base" {
				cache = dirs[1]
			}
			writeEntry(t, cache, "00", "a-d", 400, now.Add(-5*time.Hour))
			outside := t.TempDir()
			victim := writeEntry(t, outside, "", "a-d", 400, now.Add(-5*time.Hour))
			tr.beforeRemove = func() {
				shard := filepath.Join(cache, "00")
				_ = os.RemoveAll(shard)
				_ = os.Symlink(outside, shard)
			}
			_, _ = tr.Trim(t.Context())
			if !exists(victim) {
				t.Error("an entry outside the cache was removed through a swapped shard")
			}
		})
	}
}

// (3) An entry a build used since the scan stays.
func TestAnEntryRefreshedSinceTheScanStays(t *testing.T) {
	_, dirs, tr := boxes(t)
	tr.TotalMaxSize = 100
	used := writeEntry(t, dirs[1], "00", "a-d", 400, now.Add(-5*time.Hour))
	tr.beforeRemove = func() {
		if err := os.Chtimes(used, now, now); err != nil {
			t.Error(err)
		}
	}
	if _, err := tr.Trim(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !exists(used) {
		t.Error("an entry refreshed since the scan was removed")
	}
}

// (4) The free space is asked again, not added up: a volume that does not
// gain what was removed keeps the pass going, and the floor is missed by
// the real value.
func TestTheFreeSpaceIsAskedAgainNotAddedUp(t *testing.T) {
	_, dirs, tr := boxes(t)
	tr.MinFree = 1000
	tr.FreeSpace = func(string) (int64, error) { return 100, nil }
	a := writeEntry(t, dirs[1], "00", "a-d", 4000, now.Add(-5*time.Hour))
	b := writeEntry(t, dirs[2], "01", "b-d", 4000, now.Add(-4*time.Hour))

	res, err := tr.Trim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if exists(a) || exists(b) || !res.FloorMissed {
		t.Errorf("kept a %v, b %v, floor missed %v: want both gone and the floor missed", exists(a), exists(b), res.FloorMissed)
	}
}

// (5) The stamp is read again once the lock is held: a pass another box
// finished meanwhile is not repeated.
func TestTheStampIsReadAgainUnderTheLock(t *testing.T) {
	base, dirs, tr := boxes(t)
	tr.TotalMaxSize = 100
	old := writeEntry(t, dirs[1], "00", "a-d", 400, now.Add(-5*time.Hour))
	tr.afterLock = func() { touch(t, filepath.Join(base, stampFile), now.Add(-time.Minute)) }
	res, err := tr.Trim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !exists(old) || res.Skipped == "" {
		t.Errorf("kept %v, skipped %q: want the pass skipped after the lock", exists(old), res.Skipped)
	}
}
