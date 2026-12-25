package gocache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

const (
	// DefaultTotalMaxSize caps every cache kiln claimed under one base
	// together (#367): sixteen boxes with a trusted and an untrusted cache
	// each held 33 GB under the per-cache cap alone.
	DefaultTotalMaxSize int64 = 16 << 30

	// DefaultMinFree is the free space below which trimming goes on under
	// the caps. Kept low: on a disk that never has much free, a high floor
	// would cut every cache to an hour on each pass, and every gate would
	// build cold, which costs more than the space.
	DefaultMinFree int64 = 10 << 30

	// BaseInterval is how often the base pass runs at most: sixteen boxes
	// ticking at once scan the base once.
	BaseInterval = 10 * time.Minute

	// stampFile records when the base pass last ran; lockFile is held while
	// it runs.
	stampFile = ".kiln-trim-stamp"
	lockFile  = ".kiln-trim.lock"
)

// trimBase bounds every cache kiln claimed under the base together: oldest
// entries first across all of them until the total is under TotalMaxSize,
// then, while the volume has less than MinFree, further, asking the volume
// again after each removal and stopping as soon as the floor is met.
// Nothing under MinAge is removed by either rule.
//
// The base is writable by untrusted runs of the same user, so nothing found
// in it is trusted: the stamp and the lock are opened without following a
// link and used only when they are regular files, and every removal goes
// through the opened base. One box runs the pass at a time, under a lock it
// does not wait for, at most once every BaseInterval; a stamp from the
// future, of the wrong type or unreadable does not stop it.
func (t *Trimmer) trimBase(ctx context.Context, res *ports.CacheTrimResult) error {
	if t.TotalMaxSize <= 0 && t.MinFree <= 0 {
		return nil
	}
	base := filepath.Dir(t.Dir)
	if t.Dir == "" || !Owned(base) {
		return nil
	}
	now := t.now()
	if t.recentStamp(base, now, res) {
		return nil
	}
	release, err := lockBase(base)
	switch {
	case errors.Is(err, errLocked):
		res.Skipped = "another box is trimming the caches under " + base
		return nil
	case errors.Is(err, errNotRegular):
		res.Notes = append(res.Notes, fmt.Sprintf("%s in %s is not a regular file; the caches were trimmed without it",
			lockFile, base))
		release = func() {}
	case err != nil:
		return err
	}
	defer release()
	if t.afterLock != nil {
		t.afterLock()
	}
	// Another box may have finished a pass while this one waited for the
	// lock to be free.
	if t.recentStamp(base, now, nil) {
		res.Skipped = "the caches under " + base + " were trimmed by another box just now"
		return nil
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		return fmt.Errorf("gocache: open %s: %w", base, err)
	}
	defer func() { _ = root.Close() }()
	entries, err := t.claimedEntries(ctx, base)
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].mtime.Before(entries[j].mtime) })
	var total int64
	for _, e := range entries {
		total += e.size
	}

	var firstErr error
	i := 0
	// removeNext removes the oldest entry left that may go, and says how
	// much it freed; false when only entries under MinAge are left.
	removeNext := func() (int64, bool) {
		for i < len(entries) {
			e := entries[i]
			i++
			if now.Sub(e.mtime) < MinAge {
				i = len(entries) // sorted oldest first: the rest are younger
				return 0, false
			}
			removed, err := t.removeIn(root, e.rel, e)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			total -= e.size // gone or not, it no longer counts against the cap
			if removed {
				res.Files++
				res.Freed += e.size
				return e.size, true
			}
		}
		return 0, false
	}

	for t.TotalMaxSize > 0 && total > t.TotalMaxSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, ok := removeNext()
		if !ok && i >= len(entries) {
			break
		}
		res.TotalCap += n
	}

	if t.MinFree > 0 && t.FreeSpace != nil {
		free, err := t.FreeSpace(base)
		for err == nil && free < t.MinFree {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, ok := removeNext()
			if !ok && i >= len(entries) {
				break
			}
			res.FreeSpace += n
			// Asked again, not added up: the volume says what was freed.
			free, err = t.FreeSpace(base)
		}
		switch {
		case err != nil:
			if firstErr == nil {
				firstErr = err
			}
		case free < t.MinFree:
			res.FloorMissed = true
		}
	}
	if err := writeStamp(base, now); err != nil {
		res.Notes = append(res.Notes, "the trim stamp in "+base+" could not be written: "+err.Error())
	}
	return firstErr
}

// recentStamp says whether a pass ran under base within BaseInterval. A
// stamp that is not a regular file is said in res (when given) and does not
// stop the pass, nor does one from the future.
func (t *Trimmer) recentStamp(base string, now time.Time, res *ports.CacheTrimResult) bool {
	at, err := readStamp(base)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false
	case err != nil:
		if res != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("%s in %s cannot be used (%v); it is replaced", stampFile, base, err))
		}
		return false
	}
	if age := now.Sub(at); age >= 0 && age < BaseInterval {
		if res != nil {
			res.Skipped = "the caches under " + base + " were trimmed " + age.Round(time.Second).String() + " ago"
		}
		return true
	}
	return false
}

// claimedEntries are the entries of every cache directly under base that
// carries kiln's marker; anything else there is not kiln's to touch.
func (t *Trimmer) claimedEntries(ctx context.Context, base string) ([]entry, error) {
	children, err := os.ReadDir(base)
	if err != nil {
		return nil, err
	}
	var out []entry
	for _, c := range children {
		dir := filepath.Join(base, c.Name())
		if !c.IsDir() || !Owned(dir) {
			continue
		}
		entries, err := t.scan(ctx, dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			e.rel = filepath.Join(c.Name(), e.rel) // removed through the opened base
			out = append(out, e)
		}
	}
	return out, nil
}

// BaseUsage is the size of every cache kiln claimed under base, and how
// many there are: what kiln doctor shows (#367).
func BaseUsage(ctx context.Context, base string) (total int64, caches int, err error) {
	children, err := os.ReadDir(base)
	if err != nil {
		return 0, 0, err
	}
	t := &Trimmer{}
	for _, c := range children {
		dir := filepath.Join(base, c.Name())
		if !c.IsDir() || !Owned(dir) {
			continue
		}
		entries, err := t.scan(ctx, dir)
		if err != nil {
			return 0, 0, err
		}
		caches++
		for _, e := range entries {
			total += e.size
		}
	}
	return total, caches, nil
}
