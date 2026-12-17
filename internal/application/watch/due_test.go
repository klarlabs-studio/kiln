package watch

import (
	"testing"
	"time"
)

// A job the tick defers says when the box is back: the tick's start plus its
// interval (#217). A box that does not know its interval says nothing.
func TestAQueueEntrySaysWhenTheBoxTicksNext(t *testing.T) {
	start := time.Date(2026, 12, 16, 7, 40, 0, 0, time.UTC)
	job := Job{Ref: "refs/pull/158/head", SHA: "bbc0a7a"}

	w := &Watcher{Dir: "/boxes/netrun", TickEvery: 30 * time.Minute, tickStarted: start}
	if got, want := w.queueEntry(t.Context(), job).Due, start.Add(30*time.Minute); !got.Equal(want) {
		t.Errorf("Due = %s, want %s", got, want)
	}

	w.TickEvery = 0
	if got := w.queueEntry(t.Context(), job).Due; !got.IsZero() {
		t.Errorf("without an interval Due = %s, want none", got)
	}
}
