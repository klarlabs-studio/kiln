package gocache

import (
	"context"
	"errors"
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
// then, while the volume has less than MinFree, further, stopping as soon
// as the floor is met. Nothing under MinAge is removed by either rule.
//
// One box runs it at a time, under a lock it does not wait for, and at most
// once every BaseInterval. A stamp from the future, or one that cannot be
// read, does not stop it: it only spaces the passes out.
func (t *Trimmer) trimBase(ctx context.Context, res *ports.CacheTrimResult) error {
	if t.TotalMaxSize <= 0 && t.MinFree <= 0 {
		return nil
	}
	base := filepath.Dir(t.Dir)
	if t.Dir == "" || !Owned(base) {
		return nil
	}
	now := t.now()
	stamp := filepath.Join(base, stampFile)
	if info, err := os.Stat(stamp); err == nil {
		if age := now.Sub(info.ModTime()); age >= 0 && age < BaseInterval {
			res.Skipped = "the caches under " + base + " were trimmed " + age.Round(time.Second).String() + " ago"
			return nil
		}
	}
	release, err := lockBase(base)
	if errors.Is(err, errLocked) {
		res.Skipped = "another box is trimming the caches under " + base
		return nil
	}
	if err != nil {
		return err
	}
	defer release()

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
	removeNext := func() (int64, bool) {
		for i < len(entries) {
			e := entries[i]
			i++
			if now.Sub(e.mtime) < MinAge {
				i = len(entries) // sorted oldest first: the rest are younger
				return 0, false
			}
			if err := os.Remove(e.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			res.Files++
			res.Freed += e.size
			total -= e.size
			return e.size, true
		}
		return 0, false
	}

	for t.TotalMaxSize > 0 && total > t.TotalMaxSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, ok := removeNext()
		if !ok {
			break
		}
		res.TotalCap += n
	}

	if t.MinFree > 0 && t.FreeSpace != nil {
		free, err := t.FreeSpace(base)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			for free < t.MinFree {
				if err := ctx.Err(); err != nil {
					return err
				}
				n, ok := removeNext()
				if !ok {
					res.FloorMissed = true
					break
				}
				res.FreeSpace += n
				free += n
			}
		}
	}
	touchStamp(stamp, now)
	return firstErr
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
		out = append(out, entries...)
	}
	return out, nil
}

// touchStamp records the pass; a stamp that cannot be written only means
// the next box runs it again.
func touchStamp(path string, at time.Time) {
	if err := os.WriteFile(path, nil, 0o600); err == nil {
		_ = os.Chtimes(path, at, at)
	}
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
