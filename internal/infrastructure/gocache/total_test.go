package gocache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	free := int64(300)
	tr.FreeSpace = func(string) (int64, error) { return free, nil }
	a := writeEntry(t, dirs[1], "00", "a-d", 400, now.Add(-5*time.Hour))
	b := writeEntry(t, dirs[2], "01", "b-d", 400, now.Add(-4*time.Hour))
	c := writeEntry(t, dirs[0], "02", "c-d", 400, now.Add(-3*time.Hour))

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
