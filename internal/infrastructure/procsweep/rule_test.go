package procsweep

import (
	"slices"
	"testing"
	"time"
)

// The leftover rule on a process table (#237): a process of the box user
// that started during the run and whose parent chain reaches launchd
// before it reaches kiln or anything older than the run.
func TestTheLeftoverRule(t *testing.T) {
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	before, during := start.Add(-time.Hour), start.Add(time.Minute)
	const box, operator, self = 450, 501, 100
	procs := []Proc{
		{PID: 1, PPID: 0, UID: 0, Start: before, Name: "launchd"},
		{PID: self, PPID: 1, UID: box, Start: before, Name: "kiln"},
		// kiln's own work during the run, and what it starts.
		{PID: 200, PPID: self, UID: box, Start: during, Name: "git"},
		{PID: 201, PPID: 200, UID: box, Start: during, Name: "ssh"},
		// Another box of the same user, and the box user's docker VM: older
		// than the run, and their children.
		{PID: 300, PPID: 1, UID: box, Start: before, Name: "kiln"},
		{PID: 301, PPID: 300, UID: box, Start: during, Name: "warden"},
		{PID: 310, PPID: 1, UID: box, Start: before, Name: "limactl"},
		{PID: 311, PPID: 310, UID: box, Start: during, Name: "ssh"},
		// The run's escapee: setsid, parent gone, reparented to launchd.
		{PID: 400, PPID: 1, UID: box, Start: during, Name: "sh"},
		{PID: 401, PPID: 400, UID: box, Start: during, Name: "sleep"},
		// A leftover of an earlier run is older than this run: the earlier
		// run's own sweep was for it.
		{PID: 500, PPID: 1, UID: box, Start: before, Name: "old"},
		// The operator's processes are never the box user's.
		{PID: 600, PPID: 1, UID: operator, Start: during, Name: "Terminal"},
	}

	got := leftovers(procs, self, box, start)
	var pids []int
	for _, p := range got {
		pids = append(pids, p.PID)
	}
	slices.Sort(pids)
	if !slices.Equal(pids, []int{400, 401}) {
		t.Errorf("leftovers = %v, want the escapee and its child [400 401]", pids)
	}
}

// A chain that loops or names a parent the listing lacks ends at neither
// kiln nor an older process: it is a leftover, never silently skipped.
func TestABrokenChainIsALeftover(t *testing.T) {
	start := time.Now()
	during := start.Add(time.Second)
	procs := []Proc{
		{PID: 10, PPID: 11, UID: 7, Start: during},
		{PID: 11, PPID: 10, UID: 7, Start: during},
		{PID: 12, PPID: 99, UID: 7, Start: during},
	}
	if got := leftovers(procs, 1, 7, start); len(got) != 3 {
		t.Errorf("leftovers = %+v, want all three", got)
	}
}

// Only kiln itself, or a process of the box user older than the run, holds
// a process (#237 review). A child of an older process of another user (a
// cron job the running cron forked, an ssh session's shell under sshd) is
// a leftover: the box user started it, and nothing of the box's holds it.
func TestAnOlderProcessOfAnotherUserHoldsNothing(t *testing.T) {
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	before, during := start.Add(-time.Hour), start.Add(time.Minute)
	const box, self = 450, 100
	procs := []Proc{
		{PID: 1, PPID: 0, UID: 0, Start: before, Name: "launchd"},
		{PID: self, PPID: 1, UID: box, Start: before, Name: "kiln"},
		{PID: 700, PPID: 1, UID: 0, Start: before, Name: "cron"},
		{PID: 701, PPID: 700, UID: box, Start: during, Name: "sh"},
		{PID: 710, PPID: 1, UID: 0, Start: before, Name: "sshd"},
		{PID: 711, PPID: 710, UID: 0, Start: during, Name: "sshd"},
		{PID: 712, PPID: 711, UID: box, Start: during, Name: "zsh"},
	}
	var pids []int
	for _, p := range leftovers(procs, self, box, start) {
		pids = append(pids, p.PID)
	}
	slices.Sort(pids)
	if !slices.Equal(pids, []int{701, 712}) {
		t.Errorf("leftovers = %v, want the cron child and the ssh shell [701 712]", pids)
	}
}
