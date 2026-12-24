//go:build unix

package lock

import (
	"fmt"
	"testing"
	"time"
)

// simulateGroup runs nine marked boxes against the real lock on the fake
// clock: each ticks every 30 minutes, the phases spread evenly; box 0's
// first run is a 20-minute build, every other run holds the lock for 5
// seconds. A box that is told the lock is busy, or that it is another's
// turn, exits until its next tick, as a box's tick does. It returns how long
// until every box had run once, and the longest any box waited for its
// first run after it first asked.
func simulateGroup(t *testing.T, reserveAfter int) (allRan, longestWait time.Duration) {
	t.Helper()
	saved := reserveAfterAsks
	reserveAfterAsks = reserveAfter
	t.Cleanup(func() { reserveAfterAsks = saved })

	const n = 9
	const every = 30 * time.Minute
	const step = 5 * time.Second
	u, c := sharedLock(t)
	u.Every = every
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("/boxes/%d", i)
	}
	u.Boxes = func() []string { return keys }
	start := c.now

	var held *UserHeld
	var heldUntil time.Time
	firstAsk := make([]time.Time, n)
	ran := make([]bool, n)
	left := n
	for elapsed := time.Duration(0); elapsed <= 24*time.Hour; elapsed += step {
		c.now = start.Add(elapsed)
		if held != nil && !c.now.Before(heldUntil) {
			_ = held.Release()
			held = nil
		}
		for i := range n {
			phase := time.Duration(i) * every / n
			if elapsed < phase || (elapsed-phase)%every != 0 {
				continue
			}
			if firstAsk[i].IsZero() {
				firstAsk[i] = c.now
			}
			h, err := u.Acquire(keys[i], "tick")
			if err != nil {
				continue
			}
			if held != nil {
				t.Fatalf("two holders at %s", elapsed)
			}
			run := step
			if i == 0 && !ran[0] {
				run = 20 * time.Minute
			}
			held, heldUntil = h, c.now.Add(run)
			if !ran[i] {
				ran[i] = true
				left--
				if w := c.now.Sub(firstAsk[i]); w > longestWait {
					longestWait = w
				}
			}
		}
		if left == 0 {
			if held != nil {
				_ = held.Release()
			}
			return elapsed, longestWait
		}
	}
	t.Fatalf("not every box ran within a day (reserve after %d asks)", reserveAfter)
	return 0, 0
}

// The turn rule keeps the lock busy: a free lock goes to whoever asks until
// a box has been sent away three times in a row, which bounds its wait at
// three of its ticks plus a run. Strict turns (a turn from the first ask)
// leave the lock idle until the first box in line ticks again.
func TestTurnsKeepTheLockBusyAndBoundTheWait(t *testing.T) {
	strictAll, strictWait := simulateGroup(t, 0)
	all, wait := simulateGroup(t, 3)
	t.Logf("nine boxes, 30-minute ticks, one 20-minute build: strict turns: all ran after %s, longest wait %s; "+
		"turns after three asks: all ran after %s, longest wait %s", strictAll, strictWait, all, wait)
	if bound := 3*30*time.Minute + 20*time.Minute; wait > bound {
		t.Errorf("a box waited %s for its first run, more than three ticks and a run (%s)", wait, bound)
	}
	if all > strictAll {
		t.Errorf("turns after three asks took longer (%s) than strict turns (%s)", all, strictAll)
	}
}
