package lock

import (
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// #412: whether any build but entry's own waits for the machine: a place of
// another ref, waited in or only reserved by a deferred build, or a run by
// hand. entry's own ref's places don't count.
func TestOthersCountsEveryPlaceButTheRefsOwn(t *testing.T) {
	q := NewQueue(t.TempDir())
	me := pull("a", 7, "aaa")
	if n := others(t, q, me); n != 0 {
		t.Errorf("an empty line: %d others", n)
	}

	mine := join(t, q, pull("a", 7, "aaa"))
	if n := others(t, q, me); n != 0 {
		t.Errorf("only the ref's own place: %d others", n)
	}
	_ = mine.Leave()

	other := join(t, q, pull("b", 2, "bbb"))
	if n := others(t, q, me); n != 1 {
		t.Errorf("another ref waiting: %d others, want 1", n)
	}
	if err := other.Keep(); err != nil { // its wait runs out: a reservation
		t.Fatal(err)
	}
	if n := others(t, q, me); n != 1 {
		t.Errorf("another ref's reservation: %d others, want 1", n)
	}
	byHand := join(t, q, unkeyedEntry("kiln run"))
	if n := others(t, q, me); n != 2 {
		t.Errorf("a run by hand as well: %d others, want 2", n)
	}
	_ = byHand.Leave()
}

func others(t *testing.T, q *Queue, e ports.QueueEntry) int {
	t.Helper()
	n, err := q.Others(t.Context(), e)
	if err != nil {
		t.Fatal(err)
	}
	return n
}
