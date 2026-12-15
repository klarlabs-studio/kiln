package lock

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func aheadOf(t *testing.T, tk interface{ Ahead() ([]string, error) }) []string {
	t.Helper()
	got, err := tk.Ahead()
	if err != nil {
		t.Fatalf("Ahead: %v", err)
	}
	return got
}

func TestTheQueueIsFirstComeFirstServed(t *testing.T) {
	q := NewQueue(t.TempDir())
	a, err := q.Join("kiln watch /boxes/a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := q.Join("kiln watch /boxes/b")
	if err != nil {
		t.Fatal(err)
	}
	c, err := q.Join("kiln run /boxes/c")
	if err != nil {
		t.Fatal(err)
	}

	if got := aheadOf(t, a); len(got) != 0 {
		t.Errorf("the first to join has %v ahead", got)
	}
	got := aheadOf(t, c)
	if len(got) != 2 || !strings.Contains(got[0], "/boxes/a") || !strings.Contains(got[1], "/boxes/b") {
		t.Errorf("ahead of the third = %v, want a then b", got)
	}

	// The head leaves; the next in line is now first, and nobody behind it
	// moved ahead of it.
	if err := a.Leave(); err != nil {
		t.Fatal(err)
	}
	if got := aheadOf(t, b); len(got) != 0 {
		t.Errorf("after the head left, b has %v ahead", got)
	}
	if got := aheadOf(t, c); len(got) != 1 || !strings.Contains(got[0], "/boxes/b") {
		t.Errorf("after the head left, c has %v ahead, want b", got)
	}

	// Leaving twice is harmless; a rejoin goes to the back.
	if err := a.Leave(); err != nil {
		t.Errorf("second Leave: %v", err)
	}
	again, err := q.Join("kiln watch /boxes/a")
	if err != nil {
		t.Fatal(err)
	}
	if got := aheadOf(t, again); len(got) != 2 {
		t.Errorf("a rejoin has %v ahead, want b and c", got)
	}
	for _, tk := range []interface{ Leave() error }{b, c, again} {
		_ = tk.Leave()
	}
	entries, _ := os.ReadDir(q.dir)
	for _, e := range entries {
		if e.Name() != seqFile {
			t.Errorf("the line left %s behind", e.Name())
		}
	}
}

// A box agent killed while it waits must not hold the head of the line for
// ever: its ticket is dropped by the next process that looks.
func TestATicketWhoseOwnerDiedLeavesTheLine(t *testing.T) {
	dir := t.TempDir()
	q := NewQueue(dir)

	// A ticket named as Join names one, first in line, held by another
	// process.
	path := filepath.Join(dir, fmt.Sprintf("%020d", 1))
	held := make(chan struct{})
	cmd := holderSubprocess(t, path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait(); close(held) }()
	waitUntilHeld(t, path)

	mine, err := q.Join("kiln watch /boxes/mine")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mine.Leave() }()
	if got := aheadOf(t, mine); len(got) != 1 {
		t.Fatalf("a live process's ticket was not counted: %v", got)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-held

	if got := aheadOf(t, mine); len(got) != 0 {
		t.Errorf("a dead process still holds the line: %v", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the dead ticket was not removed: %v", err)
	}
}

func TestTicketsJoinedInOneProcessKeepTheirOrder(t *testing.T) {
	q := NewQueue(t.TempDir())
	var tickets []interface {
		Ahead() ([]string, error)
		Leave() error
	}
	for i := range 50 {
		tk, err := q.Join(fmt.Sprintf("kiln watch %02d", i))
		if err != nil {
			t.Fatal(err)
		}
		tickets = append(tickets, tk)
	}
	last := aheadOf(t, tickets[len(tickets)-1])
	want := make([]string, 0, 49)
	for i := range 49 {
		want = append(want, fmt.Sprintf("kiln watch %02d", i))
	}
	got := make([]string, 0, len(last))
	for _, h := range last {
		// "pid N (command), running Xs"
		_, cmd, _ := strings.Cut(h, "(")
		cmd, _, _ = strings.Cut(cmd, ")")
		got = append(got, cmd)
	}
	if !slices.Equal(got, want) {
		t.Errorf("line order %v, want join order", got)
	}
	for _, tk := range tickets {
		_ = tk.Leave()
	}
}

// The line is numbered by a counter, not the clock: a clock stepped back
// cannot put a newcomer ahead, and a number is not handed out twice.
func TestTheLineIsNumberedByACounterNotTheClock(t *testing.T) {
	dir := t.TempDir()
	q := NewQueue(dir)

	a, err := q.Join("kiln watch /boxes/a")
	if err != nil {
		t.Fatal(err)
	}
	first := a.(*Ticket).name
	_ = a.Leave()

	// The line is empty again; the next ticket still comes after.
	b, err := q.Join("kiln watch /boxes/b")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Leave() }()
	if b.(*Ticket).name <= first {
		t.Errorf("ticket %s after %s: a number was reused or went backwards", b.(*Ticket).name, first)
	}

	// A lost counter does not hand out a number already in line.
	if err := os.Remove(filepath.Join(dir, seqFile)); err != nil {
		t.Fatal(err)
	}
	c, err := q.Join("kiln watch /boxes/c")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Leave() }()
	if got := aheadOf(t, c); len(got) != 1 || !strings.Contains(got[0], "/boxes/b") {
		t.Errorf("after the counter was lost, c has %v ahead, want b", got)
	}
}
