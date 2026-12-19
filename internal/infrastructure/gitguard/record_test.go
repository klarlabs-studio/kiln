package gitguard

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// Every box of a user reads every record (Clean) while any box can be
// writing one (Watch), and an unreadable record refuses the trusted run
// (#263: kilnd's tests, and live boxes, failed at random under load). A
// record is never rewritten in place: a reader holding the old one still
// reads all of it, and the new one is a whole file of its own.
func TestARecordIsReplacedNeverRewrittenInPlace(t *testing.T) {
	repo, _, g := box(t)
	if _, err := g.Watch(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	record, err := g.record(repo)
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(record) //nolint:gosec // the test's own record
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	before, err := held.Stat()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := g.Watch(t.Context(), repo); err != nil {
		t.Fatal(err)
	}

	after, err := os.Stat(record)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Error("the record was rewritten in place: a box reading it meanwhile sees it truncated or half-written")
	}
	raw, err := io.ReadAll(held)
	if err != nil {
		t.Fatal(err)
	}
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Errorf("the record a reader held no longer parses: %v (%q)", err, raw)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(record), ".*")); len(leftovers) != 0 {
		t.Errorf("temporary files left beside the records: %v", leftovers)
	}
}

// A record another box removes between the listing and the read (an
// operator deleting it, as a refusal says) is gone, not an error.
func TestARecordThatVanishesIsNoRecord(t *testing.T) {
	_, _, g := box(t)
	pending, err := g.pending(filepath.Join(g.StateDir, "0123456789abcdef.json"))
	if err != nil || pending != nil {
		t.Errorf("pending = %v, %v; want no record and no error", pending, err)
	}
}

// The race itself (#263): one box's untrusted run starting (Watch) while
// another box's trusted run checks every record (Clean). With records
// rewritten in place, about 3% of those checks read one half-written and
// refused the trusted run ("unexpected end of JSON input"); replaced whole,
// none can.
func TestATrustedStartBesideAnotherBoxsWatchIsNeverRefused(t *testing.T) {
	repo, _, g := box(t)
	other := t.TempDir()
	write(t, filepath.Join(other, ".git", "config"), "[core]\n")
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			_, _ = g.Watch(t.Context(), other)
		}
	}()
	defer func() { stop.Store(true); <-done }()
	for i := range 500 {
		if err := g.Clean(t.Context(), repo); err != nil {
			t.Fatalf("check %d refused beside another box's watch: %v", i, err)
		}
	}
}
