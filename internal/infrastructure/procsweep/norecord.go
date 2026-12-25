package procsweep

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// UnrecordedMode is what a trusted start does with what a sweep without a
// record finds (docs/isolation.md, "Record deletion").
type UnrecordedMode int

const (
	// ObserveUnrecorded logs each process the sweep would end, and ends
	// none. The default: which processes are the box engine's cannot be
	// checked before a box has moved, and a wrong guess would end its VM at
	// every trusted start.
	ObserveUnrecorded UnrecordedMode = iota
	// EndUnrecorded ends them, as the record-based sweep ends a run's
	// leftovers.
	EndUnrecorded
)

// UnrecordedVar is the unit variable that sets the mode: "end" ends, any
// other value observes. kiln reads it from its own environment, which the
// box's unit sets, never from the clone.
const UnrecordedVar = "KILN_SWEEP_UNRECORDED"

// ParseUnrecorded is the mode a value of UnrecordedVar names.
func ParseUnrecorded(v string) UnrecordedMode {
	if strings.TrimSpace(v) == "end" {
		return EndUnrecorded
	}
	return ObserveUnrecorded
}

// String names the mode as doctor and the log say it.
func (m UnrecordedMode) String() string {
	if m == EndUnrecorded {
		return "end"
	}
	return "observe"
}

// unrecorded is the sweep without a record, at a trusted start. A run can
// delete its own record, and what it left behind then outlives every
// record-based sweep. Inside the user's run lock (a shared user), or on a
// user no other box unit runs as, no other run of the user is alive, so
// every process of the user that hangs off launchd is a leftover, but for
// kiln's own ancestry and work, the pinned engine's process tree and the
// system's own agents.
//
// In observe mode it logs one line per process it would end (pid, name,
// start, why: never its arguments or environment) and ends nothing; what
// it cannot read is logged too and stops nothing. In end mode it ends them,
// and what it cannot read keeps the trusted run out with nothing signalled.
func (s *Sweeper) unrecorded(ctx context.Context) error {
	end := s.Unrecorded == EndUnrecorded
	cannot := func(why string, err error) error {
		if end {
			return fmt.Errorf("%w: procsweep: %s, so the sweep without a record cannot tell the box's processes from a leftover: %w; nothing was ended",
				ports.ErrRunLeftovers, why, err)
		}
		s.note("procsweep: no sweep without a record", "why", why, "err", err.Error())
		return nil
	}
	if !s.Shared {
		if s.alone == nil {
			return nil
		}
		alone, err := s.alone(ctx)
		switch {
		case err != nil:
			s.note("procsweep: no sweep without a record: cannot tell whether another box runs as this user", "err", err.Error())
			return nil
		case !alone:
			s.note("procsweep: no sweep without a record: another box's unit runs as this user")
			return nil
		}
	}
	var engine int
	if s.engine != nil {
		pid, pinned, err := s.engine(ctx)
		if err != nil {
			return cannot("the process serving the pinned engine's socket cannot be read", err)
		}
		if pinned {
			engine = pid
		}
	}
	var system map[int]bool
	if s.system != nil {
		m, err := s.system(ctx)
		if err != nil {
			return cannot("the system's own agents for this user cannot be read", err)
		}
		system = m
	}
	pick := func(procs []Proc) []Proc { return unkept(procs, s.Self, s.UID, engine, system) }
	if !end {
		procs, err := s.list()
		if err != nil {
			return cannot("the processes cannot be listed", err)
		}
		for _, p := range s.scoped(pick(procs)) {
			s.note("procsweep: a sweep without a record would end this process (observe mode)",
				"pid", p.PID, "name", p.Name, "start", p.Start.UTC().Format(time.RFC3339), "why", whyLeftover(p, procs))
		}
		return nil
	}
	run := &runSweep{s: s, pick: pick}
	if err := run.sweep(ctx); err != nil {
		return fmt.Errorf("%w: %w; stop them, and the next trusted run sweeps again", ports.ErrRunLeftovers, err)
	}
	return nil
}

func (s *Sweeper) note(msg string, kv ...any) {
	if s.Note != nil {
		s.Note(msg, kv...)
	}
}

// unkept are the processes of uid a sweep without a record would end:
// every one but self and its ancestors, and those whose parent chain
// reaches self, the root of the engine's tree (the oldest ancestor of
// engine below launchd that is uid's) or a system agent.
func unkept(procs []Proc, self, uid, engine int, system map[int]bool) []Proc {
	byPID := make(map[int]Proc, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	roots := map[int]bool{self: true}
	for pid := range system {
		roots[pid] = true
	}
	if p, ok := byPID[engine]; ok && engine > 1 {
		seen := map[int]bool{p.PID: true}
		for {
			parent, ok := byPID[p.PPID]
			if !ok || parent.PID <= 1 || parent.UID != uid || seen[parent.PID] {
				break
			}
			seen[parent.PID] = true
			p = parent
		}
		roots[p.PID] = true
	}
	ancestors := map[int]bool{}
	for p, ok := byPID[self]; ok && p.PPID > 1 && !ancestors[p.PPID]; p, ok = byPID[p.PPID] {
		ancestors[p.PPID] = true
	}
	var out []Proc
	for _, p := range procs {
		if p.UID != uid || p.PID <= 1 || ancestors[p.PID] || reaches(p, byPID, roots) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// reaches says whether p or a process on its parent chain is one of roots.
func reaches(p Proc, byPID map[int]Proc, roots map[int]bool) bool {
	seen := map[int]bool{}
	for {
		if roots[p.PID] {
			return true
		}
		if seen[p.PID] || p.PPID <= 1 {
			return false
		}
		seen[p.PID] = true
		parent, ok := byPID[p.PPID]
		if !ok {
			return false
		}
		p = parent
	}
}

// whyLeftover is why the sweep would end p, in kiln's words.
func whyLeftover(p Proc, procs []Proc) string {
	byPID := make(map[int]Proc, len(procs))
	for _, q := range procs {
		byPID[q.PID] = q
	}
	seen := map[int]bool{p.PID: true}
	for pid := p.PPID; ; {
		switch {
		case pid <= 1:
			return "its parent chain reaches launchd without kiln, the box's engine or a system agent"
		case seen[pid]:
			return "its parent chain loops"
		}
		seen[pid] = true
		parent, ok := byPID[pid]
		if !ok {
			return fmt.Sprintf("its parent chain breaks at pid %d", pid)
		}
		pid = parent.PPID
	}
}
