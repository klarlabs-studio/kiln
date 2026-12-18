package procsweep

import (
	"errors"
	"os"
	"path/filepath"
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
}

func (tb *table) list() ([]Proc, error) { return tb.procs, nil }

func (tb *table) kill(pid int, sig syscall.Signal) error {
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
	tb.procs = []Proc{{PID: 400, PPID: 1, UID: 450, Start: time.Now().Add(time.Second), Name: "respawner"}}

	err = sweep.Finish(t.Context())
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("Finish = %v, want the survivor named", err)
	}
	if err := s.Clean(t.Context(), "/box/repo"); !errors.Is(err, ports.ErrRunLeftovers) {
		t.Fatalf("Clean = %v, want ErrRunLeftovers while it survives", err)
	}
	// Another repository's trusted run is not this one's record.
	if err := s.Clean(t.Context(), "/box/other"); err != nil {
		t.Errorf("another repository refused: %v", err)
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
	tb.procs = []Proc{{PID: 400, PPID: 1, UID: 450, Start: time.Now().Add(time.Second)}}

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
	s := ForThisBox()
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
