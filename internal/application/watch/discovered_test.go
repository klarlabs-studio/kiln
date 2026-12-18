package watch

import (
	"testing"
	"time"
)

// #192: the time to a result is measured from the first time the box found
// the commit eligible, across deferrals, not from the attempt that finally
// got a slot. A job deferred on a full machine and built a tick later
// records the first tick's discovery.
func TestARunRecordsWhenItsCommitWasFirstFoundEligible(t *testing.T) {
	f := newFixture(t)
	f.alreadyWatching(t)
	f.upstream.Commit("second", "app.txt", "two\n")
	t0 := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	now := t0
	f.watcher.Now = func() time.Time { return now }
	slots := &fakeSlots{free: 0}
	f.watcher.Admission.Slots = slots

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 0 || len(res.Deferred) != 1 {
		t.Fatalf("first tick: executed %d, deferred %d; want the job deferred", len(res.Executed), len(res.Deferred))
	}

	now = t0.Add(5 * time.Minute)
	slots.free = 1
	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || res.Executed[0].Run == nil {
		t.Fatalf("second tick: executed %+v", res.Executed)
	}
	r := res.Executed[0].Run
	if r.Timing == nil || r.Timing.Discovered != t0.Format(time.RFC3339) {
		t.Errorf("timing %+v: want discovered %s, the first tick's", r.Timing, t0.Format(time.RFC3339))
	}
	if r.Timing == nil || r.Timing.SlotWait == "" || r.Timing.LoadWait == "" {
		t.Errorf("timing %+v: want the slot and load waits recorded", r.Timing)
	}
}
