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

// #414: a held rerun gives up its ref's reservation, so it no longer counts
// against another held rerun's idle check; a place a build waits in, and
// another ref's, stay.
func TestWithdrawDropsOnlyTheRefsReservations(t *testing.T) {
	q := NewQueue(t.TempDir())
	a, b := pull("a", 7, "aaa"), pull("b", 2, "bbb")
	if err := join(t, q, a).Keep(); err != nil {
		t.Fatal(err)
	}
	if err := join(t, q, b).Keep(); err != nil {
		t.Fatal(err)
	}
	if err := q.Withdraw(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if n := others(t, q, b); n != 0 {
		t.Errorf("a's reservation still counts for b: %d others", n)
	}
	if n := others(t, q, a); n != 1 {
		t.Errorf("b's reservation went too: %d others for a, want 1", n)
	}
	waiting := join(t, q, a)
	defer func() { _ = waiting.Leave() }()
	if err := q.Withdraw(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if n := others(t, q, b); n != 1 {
		t.Errorf("a waiting build's place was removed: %d others for b, want 1", n)
	}
}

// Only the held revision's own place goes: a newer revision of the same
// ref, reserved by another box, keeps its place.
func TestWithdrawKeepsANewerRevisionsPlace(t *testing.T) {
	q := NewQueue(t.TempDir())
	if err := join(t, q, pull("a", 7, "ccc")).Keep(); err != nil {
		t.Fatal(err)
	}
	if err := q.Withdraw(t.Context(), pull("a", 7, "aaa")); err != nil {
		t.Fatal(err)
	}
	if n := others(t, q, pull("b", 2, "bbb")); n != 1 {
		t.Errorf("the newer revision's place went: %d others, want 1", n)
	}
}
