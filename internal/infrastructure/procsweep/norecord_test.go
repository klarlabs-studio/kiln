package procsweep

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// A box user's processes at a trusted start, inside the user's run lock:
// launchd's children are kiln's own ancestry, the box's engine (colima's
// hostagent with the ssh that serves the pinned socket, and the VM), the
// system's own per-user agents, a sibling box's tick waiting for the lock,
// and a process an earlier run left behind after deleting its record.
func boxAtStart(now time.Time) []Proc {
	return []Proc{
		{PID: 1, PPID: 0, UID: 0, Start: now.Add(-48 * time.Hour), Name: "launchd"},
		{PID: 90, PPID: 1, UID: 450, Start: now.Add(-time.Minute), Name: "sh (kiln-box)"},
		{PID: 100, PPID: 90, UID: 450, Start: now.Add(-time.Minute), Name: "kiln"},
		{PID: 101, PPID: 100, UID: 450, Start: now.Add(-time.Second), Name: "git"},
		{PID: 200, PPID: 1, UID: 450, Start: now.Add(-12 * time.Hour), Name: "limactl hostagent"},
		{PID: 201, PPID: 200, UID: 450, Start: now.Add(-12 * time.Hour), Name: "ssh (docker.sock)"},
		{PID: 202, PPID: 200, UID: 450, Start: now.Add(-12 * time.Hour), Name: "vz"},
		{PID: 300, PPID: 1, UID: 450, Start: now.Add(-2 * time.Hour), Name: "trustd"},
		{PID: 310, PPID: 1, UID: 450, Start: now.Add(-20 * time.Second), Name: "kiln (sibling tick)"},
		{PID: 400, PPID: 1, UID: 450, Start: now.Add(-30 * time.Minute), Name: "escapee"},
		{PID: 401, PPID: 400, UID: 450, Start: now.Add(-30 * time.Minute), Name: "escapee's child"},
		{PID: 500, PPID: 1, UID: 451, Start: now.Add(-time.Minute), Name: "another user's process"},
	}
}

// recordFree is a sweeper in end mode on a shared user, holding its run
// lock, with no engine pinned and the system's agent at pid 300.
func recordFree(t *testing.T, tb *table) *Sweeper {
	t.Helper()
	held := true
	s := sharedSweeper(t, tb, &held)
	s.Unrecorded = EndUnrecorded
	s.engine = func(context.Context) (int, bool, error) { return 0, false, nil }
	s.system = func(context.Context) (map[int]bool, error) { return map[int]bool{300: true}, nil }
	return s
}

// A run can delete its own sweep record, and what it left behind then
// outlived every later sweep (docs/isolation.md, "Record deletion"). Inside
// the user's run lock no other run of the user is alive, so a trusted start
// sweeps without a record: everything of the box user that hangs off
// launchd goes, but kiln's own ancestry, the engine's process tree and the
// system's own agents. A sibling's tick waiting for the lock goes too, and
// costs only that tick.
func TestATrustedStartSweepsWithoutARecord(t *testing.T) {
	tb := &table{procs: boxAtStart(time.Now())}
	s := recordFree(t, tb)
	if err := s.Clean(t.Context(), "/box/repo"); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	killed := slices.Sorted(slices.Values(tb.killed))
	if want := []int{200, 201, 202, 310, 400, 401}; !slices.Equal(killed, want) {
		t.Errorf("killed %v, want %v: with no engine pinned, all but kiln's and the system's", killed, want)
	}
}

// End mode cannot tie an engine to anything a run cannot replace: its socket
// is in the box user's home, where a run can serve its own, and its program
// is one a run can start too. So with an engine pinned it ends nothing and
// keeps the trusted run out, saying why (#262 review).
func TestEndModeRefusesWithAnEnginePinned(t *testing.T) {
	tb := &table{procs: boxAtStart(time.Now())}
	s := recordFree(t, tb)
	s.engine = func(context.Context) (int, bool, error) { return 201, true, nil }
	err := s.Clean(t.Context(), "/box/repo")
	if !errors.Is(err, ports.ErrRunLeftovers) || !strings.Contains(err.Error(), "engine") {
		t.Fatalf("Clean = %v, want ErrRunLeftovers naming the pinned engine", err)
	}
	if len(tb.sent) != 0 {
		t.Errorf("signalled %v, want nothing", tb.sent)
	}
}

// A process that ends between the sweep and its end can register a job: the
// scheduled-job check runs again after the sweep without a record ended
// something (#262 review).
func TestTheScheduledCheckRunsAgainAfterTheSweepEndedSomething(t *testing.T) {
	tb := &table{procs: boxAtStart(time.Now())}
	s := recordFree(t, tb)
	s.scheduled = func(context.Context) ([]string, error) {
		if slices.Contains(tb.killed, 400) {
			return []string{"crontab of the box user"}, nil
		}
		return nil, nil
	}
	if err := s.Clean(t.Context(), "/box/repo"); !errors.Is(err, ports.ErrRunLeftovers) {
		t.Fatalf("Clean = %v, want ErrRunLeftovers: a job registered before its end", err)
	}
}

// An engine is pinned but kiln cannot tell which process serves its socket
// (it does not answer, or the peer cannot be read): the engine's processes
// cannot be told from a leftover. Nothing is signalled, and the trusted run
// waits, as it does while it cannot look into that engine (#262).
func TestAnEngineWhosePeerCannotBeReadKeepsTrustedRunsOut(t *testing.T) {
	tb := &table{procs: boxAtStart(time.Now())}
	s := recordFree(t, tb)
	s.engine = func(context.Context) (int, bool, error) { return 0, true, errors.New("connection refused") }
	err := s.Clean(t.Context(), "/box/repo")
	if !errors.Is(err, ports.ErrRunLeftovers) {
		t.Fatalf("Clean = %v, want ErrRunLeftovers", err)
	}
	if len(tb.sent) != 0 {
		t.Errorf("signalled %v, want nothing", tb.sent)
	}
}

// The engine's pid is read before the listing: one the listing does not
// show cannot be told apart, and is "cannot read", never "no engine"
// (#262 review).
func TestAnEnginePidTheListingDoesNotShowCannotBeRead(t *testing.T) {
	tb := &table{procs: boxAtStart(time.Now())}
	s := recordFree(t, tb)
	s.Unrecorded = ObserveUnrecorded
	var n notes
	s.Note = n.note
	s.engine = func(context.Context) (int, bool, error) { return 999, true, nil }
	if err := s.Clean(t.Context(), "/box/repo"); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if len(n.lines) != 1 || !strings.Contains(n.lines[0]["msg"].(string), "no sweep without a record") {
		t.Errorf("logged %v, want only that it cannot tell", n.lines)
	}
}

// The system's own agents cannot be read: they cannot be told from a
// leftover either, and the trusted run waits.
func TestSystemAgentsThatCannotBeReadKeepTrustedRunsOut(t *testing.T) {
	tb := &table{procs: boxAtStart(time.Now())}
	s := recordFree(t, tb)
	s.system = func(context.Context) (map[int]bool, error) { return nil, errors.New("launchctl failed") }
	if err := s.Clean(t.Context(), "/box/repo"); !errors.Is(err, ports.ErrRunLeftovers) {
		t.Fatalf("Clean = %v, want ErrRunLeftovers", err)
	}
	if len(tb.sent) != 0 {
		t.Errorf("signalled %v, want nothing", tb.sent)
	}
}

// notes collects what the sweep without a record logs.
type notes struct{ lines []map[string]any }

func (n *notes) note(msg string, kv ...any) {
	line := map[string]any{"msg": msg}
	for i := 0; i+1 < len(kv); i += 2 {
		line[kv[i].(string)] = kv[i+1]
	}
	n.lines = append(n.lines, line)
}

// Observe mode, the default: the sweep without a record logs one line per
// process it would end (pid, name, start, why) and ends none. What it cannot
// read is logged too, and keeps nothing out.
func TestObserveModeLogsWhatItWouldEndAndEndsNothing(t *testing.T) {
	now := time.Now()
	tb := &table{procs: boxAtStart(now)}
	s := recordFree(t, tb)
	s.Unrecorded = ObserveUnrecorded
	s.engine = func(context.Context) (int, bool, error) { return 201, true, nil }
	var n notes
	s.Note = n.note
	if err := s.Clean(t.Context(), "/box/repo"); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if len(tb.sent) != 0 {
		t.Errorf("signalled %v, want nothing in observe mode", tb.sent)
	}
	// What it spares is logged too, so the days of observing show it.
	spared := map[int]string{}
	var pids []int
	for _, l := range n.lines {
		msg := l["msg"].(string)
		if strings.Contains(msg, "spares") {
			spared[l["pid"].(int)] = msg
			if l["name"] == nil || l["start"] == nil {
				t.Errorf("spared line %v has no name or start", l)
			}
			if strings.Contains(msg, "engine") && l["root"] != 200 {
				t.Errorf("engine line %v does not name the tree's root 200", l)
			}
			continue
		}
		if !strings.Contains(msg, "would end") {
			t.Errorf("unexpected line %v", l)
			continue
		}
		pids = append(pids, l["pid"].(int))
		for _, k := range []string{"name", "start", "why"} {
			if l[k] == nil || l[k] == "" {
				t.Errorf("line %v has no %s", l, k)
			}
		}
		if len(l) != 5 {
			t.Errorf("line %v carries more than pid, name, start and why", l)
		}
	}
	if want := []int{310, 400, 401}; !slices.Equal(slices.Sorted(slices.Values(pids)), want) {
		t.Errorf("logged %v, want %v", pids, want)
	}
	for pid, what := range map[int]string{200: "engine", 201: "engine", 202: "engine", 300: "system agent"} {
		if !strings.Contains(spared[pid], what) {
			t.Errorf("pid %d: spared as %q, want it logged as spared as %s", pid, spared[pid], what)
		}
	}

	t.Run("what it cannot read", func(t *testing.T) {
		tb := &table{procs: boxAtStart(now)}
		s := recordFree(t, tb)
		s.Unrecorded = ObserveUnrecorded
		var n notes
		s.Note = n.note
		s.engine = func(context.Context) (int, bool, error) { return 0, true, errors.New("connection refused") }
		if err := s.Clean(t.Context(), "/box/repo"); err != nil {
			t.Fatalf("Clean = %v, want nil: observe mode keeps nothing out", err)
		}
		if len(tb.sent) != 0 || len(n.lines) != 1 || !strings.Contains(n.lines[0]["msg"].(string), "no sweep without a record") {
			t.Errorf("signalled %v, logged %v; want nothing signalled and one line saying why", tb.sent, n.lines)
		}
	})
}

// A box alone on its user sweeps without a record only when no other box
// unit runs as its user; when that is not so, or cannot be read, it does
// not, and says why.
func TestABoxAloneOnItsUserSweepsWithoutARecordOnlyWhenItIs(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		alone  bool
		err    error
		killed []int
	}{
		"alone":     {alone: true, killed: []int{200, 201, 202, 310, 400, 401}},
		"not alone": {alone: false},
	} {
		t.Run(name, func(t *testing.T) {
			tb := &table{procs: boxAtStart(now)}
			s := testSweeper(t, tb)
			s.Unrecorded = EndUnrecorded
			var n notes
			s.Note = n.note
			s.engine = func(context.Context) (int, bool, error) { return 0, false, nil }
			s.system = func(context.Context) (map[int]bool, error) { return map[int]bool{300: true}, nil }
			s.alone = func(context.Context) (bool, error) { return tc.alone, tc.err }
			if err := s.Clean(t.Context(), "/box/repo"); err != nil {
				t.Fatalf("Clean: %v", err)
			}
			if got := slices.Sorted(slices.Values(tb.killed)); !slices.Equal(got, tc.killed) {
				t.Errorf("killed %v, want %v", got, tc.killed)
			}
			if tc.killed == nil && len(n.lines) != 1 {
				t.Errorf("logged %v, want one line saying why it did not sweep", n.lines)
			}
		})
	}
}

func TestTheModeComesFromItsVariable(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  UnrecordedMode
	}{
		{"", ObserveUnrecorded}, {"observe", ObserveUnrecorded}, {"end", EndUnrecorded},
		{"  end\n", EndUnrecorded}, {"End", ObserveUnrecorded}, {"yes", ObserveUnrecorded},
	} {
		if got := ParseUnrecorded(tc.value); got != tc.want {
			t.Errorf("ParseUnrecorded(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// End mode on a box alone on its user: when that cannot be told, the
// trusted run is kept out, as for anything else it cannot read; observe mode
// logs it (#262 review).
func TestEndModeKeepsOutWhenItCannotTellWhetherTheBoxIsAlone(t *testing.T) {
	for mode, wantErr := range map[UnrecordedMode]bool{EndUnrecorded: true, ObserveUnrecorded: false} {
		tb := &table{procs: boxAtStart(time.Now())}
		s := testSweeper(t, tb)
		s.Unrecorded = mode
		s.engine = func(context.Context) (int, bool, error) { return 0, false, nil }
		s.alone = func(context.Context) (bool, error) { return false, errors.New("permission denied") }
		err := s.Clean(t.Context(), "/box/repo")
		if got := errors.Is(err, ports.ErrRunLeftovers); got != wantErr {
			t.Errorf("%v mode: Clean = %v, want kept out %v", mode, err, wantErr)
		}
		if len(tb.sent) != 0 {
			t.Errorf("%v mode: signalled %v", mode, tb.sent)
		}
	}
}
