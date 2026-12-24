package procsweep

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// table is a process listing a test controls.
type table struct {
	procs  []Proc
	killed []int
	// survive keeps these pids listed whatever is sent to them.
	survive map[int]bool
	// sent is every signal, "pid SIG".
	sent []string
	// onStop runs when a pid is stopped, as the world moves on.
	onStop func(pid int)
}

func (tb *table) list() ([]Proc, error) { return slices.Clone(tb.procs), nil }

func (tb *table) kill(pid int, sig syscall.Signal) error {
	tb.sent = append(tb.sent, fmt.Sprintf("%d %s", pid, sigName(sig)))
	if sig == syscall.SIGSTOP && tb.onStop != nil {
		tb.onStop(pid)
	}
	if sig != syscall.SIGKILL {
		return nil
	}
	tb.killed = append(tb.killed, pid)
	if tb.survive[pid] {
		return nil
	}
	for i, p := range tb.procs {
		if p.PID == pid {
			tb.procs = append(tb.procs[:i], tb.procs[i+1:]...)
			break
		}
	}
	return nil
}

func testSweeper(t *testing.T, tb *table) *Sweeper {
	t.Helper()
	return &Sweeper{Dir: t.TempDir(), UID: 450, Self: 100, GOOS: "darwin", list: tb.list, kill: tb.kill, now: time.Now}
}

func TestASweepKillsTheRunsLeftoversAndClearsItsRecord(t *testing.T) {
	tb := &table{}
	s := testSweeper(t, tb)
	sweep, err := s.Begin(t.Context(), "/box/repo")
	if err != nil {
		t.Fatal(err)
	}
	tb.procs = []Proc{
		{PID: 1, PPID: 0, UID: 0, Start: time.Now().Add(-time.Hour)},
		{PID: 400, PPID: 1, UID: 450, Start: time.Now().Add(time.Second)},
	}
	if err := sweep.Finish(t.Context()); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(tb.killed) != 1 || tb.killed[0] != 400 {
		t.Errorf("killed %v, want [400]", tb.killed)
	}
	if records(t, s) != 0 {
		t.Error("a sweep that proved the box clean kept its record")
	}
}

// A leftover that will not go (a respawning launchd job, say) fails the
// sweep, and its record keeps trusted runs out until a later sweep proves
// the box clean (#237).
func TestALeftoverThatWillNotGoKeepsTrustedRunsOut(t *testing.T) {
	tb := &table{survive: map[int]bool{400: true}}
	s := testSweeper(t, tb)
	sweep, err := s.Begin(t.Context(), "/box/repo")
	if err != nil {
		t.Fatal(err)
	}
	tb.procs = []Proc{kilnAt(time.Now().Add(-time.Hour)), {PID: 400, PPID: 1, UID: 450, Start: time.Now().Add(time.Second), Name: "respawner"}}

	err = sweep.Finish(t.Context())
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("Finish = %v, want the survivor named", err)
	}
	if err := s.Clean(t.Context(), "/box/repo"); !errors.Is(err, ports.ErrRunLeftovers) {
		t.Fatalf("Clean = %v, want ErrRunLeftovers while it survives", err)
	}
	// Gone (the operator stopped it): the next trusted run starts.
	tb.survive = nil
	if err := s.Clean(t.Context(), "/box/repo"); err != nil {
		t.Fatalf("Clean = %v once it is gone", err)
	}
	if records(t, s) != 0 {
		t.Error("the record stayed after a clean sweep")
	}
}

// kiln died mid-run: the record from the run's start remains, and the
// next trusted run sweeps from that start before it begins.
func TestAKilnThatDiedMidRunIsSweptBeforeTheNextTrustedRun(t *testing.T) {
	tb := &table{}
	s := testSweeper(t, tb)
	if _, err := s.Begin(t.Context(), "/box/repo"); err != nil {
		t.Fatal(err)
	}
	// No Finish: the process was killed. A new kiln, a new pid.
	s2 := testSweeper(t, tb)
	s2.Dir, s2.Self = s.Dir, 101
	// The new kiln started after the dead run's leftover: only the record
	// reaches back to it.
	tb.procs = []Proc{
		{PID: 400, PPID: 1, UID: 450, Start: time.Now().Add(time.Second)},
		{PID: 101, PPID: 1, UID: 450, Start: time.Now().Add(time.Minute), Name: "kiln"},
	}

	if err := s2.Clean(t.Context(), "/box/repo"); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if len(tb.killed) != 1 || tb.killed[0] != 400 {
		t.Errorf("killed %v, want the dead run's leftover", tb.killed)
	}
}

// A box running as a login user (the operator) cannot tell a run's
// processes from the operator's: it does not sweep, and says so.
func TestAnOperatorUserBoxDoesNotSweep(t *testing.T) {
	for _, uid := range []int{0, 501, 1000} {
		s := &Sweeper{Dir: t.TempDir(), UID: uid, Self: os.Getpid(), GOOS: "darwin"}
		if _, err := s.Begin(t.Context(), "/box/repo"); !errors.Is(err, ports.ErrSweepUnavailable) {
			t.Errorf("uid %d: Begin = %v, want ErrSweepUnavailable", uid, err)
		}
	}
	// Linux: Landlock keeps a run without secrets off .git and PATH, and
	// every descendant keeps that domain; there is nothing to sweep for.
	s := &Sweeper{Dir: t.TempDir(), UID: 450, Self: os.Getpid(), GOOS: "linux"}
	if _, err := s.Begin(t.Context(), "/box/repo"); !errors.Is(err, ports.ErrSweepUnavailable) {
		t.Errorf("linux: Begin = %v, want ErrSweepUnavailable", err)
	}
}

func records(t *testing.T, s *Sweeper) int {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(s.Dir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return len(m)
}

// This test process runs as a login account (or on Linux): ForThisBox
// either has nothing to do or says it cannot sweep, and records nothing.
func TestForThisBoxOnALoginAccountSweepsNothing(t *testing.T) {
	s := ForThisBox(false)
	if s == nil {
		return
	}
	if os.Getuid() > 0 && os.Getuid() < firstLoginUID {
		t.Skip("running as a box user")
	}
	if _, err := s.Begin(t.Context(), t.TempDir()); !errors.Is(err, ports.ErrSweepUnavailable) {
		t.Errorf("Begin = %v, want ErrSweepUnavailable", err)
	}
	if err := s.Clean(t.Context(), t.TempDir()); err != nil {
		t.Errorf("Clean = %v", err)
	}
}

func sigName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGSTOP:
		return "STOP"
	case syscall.SIGKILL:
		return "KILL"
	case syscall.SIGCONT:
		return "CONT"
	}
	return sig.String()
}

// kilnAt is this kiln in a listing, started at start.
func kilnAt(start time.Time) Proc {
	return Proc{PID: 100, PPID: 1, UID: 450, Start: start, Name: "kiln"}
}

// pid reuse (#237 review): a leftover that exits between the listing and
// the kill can hand its pid to another process of the box user. A pid is
// killed only when, stopped, a fresh listing still shows the same process
// (the same start); anything else that was stopped is let go on.
func TestAReusedPIDIsNotKilled(t *testing.T) {
	tb := &table{}
	s := testSweeper(t, tb)
	sweep, err := s.Begin(t.Context(), "/box/repo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tb.procs = []Proc{kilnAt(now.Add(-time.Hour)), {PID: 400, PPID: 1, UID: 450, Start: now.Add(time.Second), Name: "escapee"}}
	tb.onStop = func(pid int) {
		if pid != 400 {
			return
		}
		// The escapee exited before the stop; its pid now names another
		// box's process, held by that box's kiln.
		tb.procs = []Proc{
			kilnAt(now.Add(-time.Hour)),
			{PID: 300, PPID: 1, UID: 450, Start: now.Add(-time.Hour), Name: "other kiln"},
			{PID: 400, PPID: 300, UID: 450, Start: now.Add(2 * time.Second), Name: "other box's helper"},
		}
		tb.onStop = nil
	}

	if err := sweep.Finish(t.Context()); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if slices.Contains(tb.sent, "400 KILL") {
		t.Errorf("killed a reused pid: %v", tb.sent)
	}
	if !slices.Contains(tb.sent, "400 CONT") {
		t.Errorf("left a reused pid stopped: %v", tb.sent)
	}
}

// Boxes share the _kiln uid by default (ADR 0015), and every box's kiln,
// and the box user's docker VM, hang off launchd. A trusted start without a
// record sweeps nothing (#237 re-review): a sweep from this kiln's start
// killed a sibling box's kiln that restarted after it, and its VM, again
// after every restart. With a record, a sibling that started before the
// recorded run survives too.
func TestATrustedStartLeavesTheOtherBoxesAlone(t *testing.T) {
	now := time.Now()
	box := func() []Proc {
		return []Proc{
			{PID: 1, PPID: 0, UID: 0, Start: now.Add(-48 * time.Hour), Name: "launchd"},
			kilnAt(now.Add(-24 * time.Hour)),
			{PID: 300, PPID: 1, UID: 450, Start: now.Add(-time.Hour), Name: "kiln (box B, restarted)"},
			{PID: 301, PPID: 300, UID: 450, Start: now.Add(-time.Hour), Name: "box B's step"},
			{PID: 310, PPID: 1, UID: 450, Start: now.Add(-12 * time.Hour), Name: "limactl"},
		}
	}

	t.Run("no record", func(t *testing.T) {
		tb := &table{procs: box()}
		s := testSweeper(t, tb)
		if err := s.Clean(t.Context(), "/box/repo"); err != nil {
			t.Fatalf("Clean: %v", err)
		}
		if len(tb.sent) != 0 {
			t.Errorf("signalled %v, want nothing: no run of this box is pending", tb.sent)
		}
	})

	t.Run("a record from a later run", func(t *testing.T) {
		tb := &table{procs: box()}
		s := testSweeper(t, tb)
		if _, err := s.Begin(t.Context(), "/box/repo"); err != nil {
			t.Fatal(err)
		}
		// That kiln died mid-run; its run left one process behind.
		tb.procs = append(tb.procs, Proc{PID: 400, PPID: 1, UID: 450, Start: time.Now().Add(time.Second), Name: "escapee"})
		if err := s.Clean(t.Context(), "/box/repo"); err != nil {
			t.Fatalf("Clean: %v", err)
		}
		if !slices.Equal(tb.killed, []int{400}) {
			t.Errorf("killed %v, want only the run's escapee [400]", tb.killed)
		}
	})
}

// A record from before the machine booted names a run nothing of which can
// still be alive (#237 final review): kiln died with the machine (a reboot,
// an upgrade). Sweeping from it would stop every sibling box's kiln and the
// docker VM, all started since the boot. The record goes, nothing is
// signalled, and the scheduled-job check still runs.
func TestARecordFromBeforeTheBootSweepsNothing(t *testing.T) {
	now := time.Now()
	booted := now.Add(-10 * time.Minute)
	procs := []Proc{
		{PID: 1, PPID: 0, UID: 0, Start: booted, Name: "launchd"},
		{PID: 300, PPID: 1, UID: 450, Start: booted.Add(time.Minute), Name: "kiln (box B)"},
		{PID: 301, PPID: 300, UID: 450, Start: booted.Add(time.Minute), Name: "box B's step"},
		{PID: 310, PPID: 1, UID: 450, Start: booted.Add(2 * time.Minute), Name: "limactl"},
		kilnAt(booted.Add(3 * time.Minute)),
	}
	begin := func(t *testing.T, tb *table) *Sweeper {
		t.Helper()
		s := testSweeper(t, tb)
		s.now = func() time.Time { return now.Add(-time.Hour) }
		if _, err := s.Begin(t.Context(), "/box/repo"); err != nil {
			t.Fatal(err)
		}
		s.now = time.Now
		s.boot = func() (time.Time, error) { return booted, nil }
		return s
	}

	t.Run("swept nothing", func(t *testing.T) {
		tb := &table{procs: slices.Clone(procs)}
		s := begin(t, tb)
		if err := s.Clean(t.Context(), "/box/repo"); err != nil {
			t.Fatalf("Clean: %v", err)
		}
		if len(tb.sent) != 0 {
			t.Errorf("signalled %v, want nothing: the recorded run died with the machine", tb.sent)
		}
		if records(t, s) != 0 {
			t.Error("the record from before the boot stayed")
		}
	})

	t.Run("scheduled work still refuses", func(t *testing.T) {
		tb := &table{procs: slices.Clone(procs)}
		s := begin(t, tb)
		s.scheduled = func(context.Context) ([]string, error) { return []string{"crontab: * * * * * sh x"}, nil }
		if err := s.Clean(t.Context(), "/box/repo"); !errors.Is(err, ports.ErrRunLeftovers) {
			t.Errorf("Clean = %v, want the crontab to keep trusted runs out", err)
		}
	})

	t.Run("boot time unreadable", func(t *testing.T) {
		tb := &table{procs: append(slices.Clone(procs), Proc{PID: 400, PPID: 1, UID: 450, Start: now.Add(time.Second), Name: "escapee"})}
		s := begin(t, tb)
		s.boot = func() (time.Time, error) { return time.Time{}, errors.New("no sysctl") }
		if err := s.Clean(t.Context(), "/box/repo"); err != nil {
			t.Fatalf("Clean: %v", err)
		}
		if !slices.Contains(tb.killed, 400) {
			t.Errorf("killed %v: a boot time kiln cannot read must not skip the sweep", tb.killed)
		}
	})
}

// A job that fires between the sweep and the scheduled-jobs check can start
// a process neither saw. Finish and Clean sweep again after the check
// (sweep, check, sweep), so nothing started in between survives (#292
// review).
func TestWhatStartsDuringTheScheduledCheckIsSwept(t *testing.T) {
	late := Proc{PID: 500, PPID: 1, UID: 450, Name: "fired"}
	fire := func(tb *table) func(context.Context) ([]string, error) {
		return func(context.Context) ([]string, error) {
			p := late
			p.Start = time.Now().Add(time.Second)
			tb.procs = append(tb.procs, p)
			return nil, nil
		}
	}
	t.Run("Finish", func(t *testing.T) {
		tb := &table{}
		s := testSweeper(t, tb)
		s.scheduled = fire(tb)
		sweep, err := s.Begin(t.Context(), "/box/repo")
		if err != nil {
			t.Fatal(err)
		}
		if err := sweep.Finish(t.Context()); err != nil {
			t.Fatalf("Finish: %v", err)
		}
		if !slices.Contains(tb.killed, 500) {
			t.Errorf("killed %v: what started during the check survived", tb.killed)
		}
	})
	t.Run("Clean", func(t *testing.T) {
		tb := &table{}
		s := testSweeper(t, tb)
		if _, err := s.Begin(t.Context(), "/box/repo"); err != nil {
			t.Fatal(err)
		}
		s.scheduled = fire(tb)
		if err := s.Clean(t.Context(), "/box/repo"); err != nil {
			t.Fatalf("Clean: %v", err)
		}
		if !slices.Contains(tb.killed, 500) {
			t.Errorf("killed %v: what started during the check survived", tb.killed)
		}
	})
}
