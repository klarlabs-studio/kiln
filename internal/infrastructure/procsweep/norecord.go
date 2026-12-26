package procsweep

import (
	"context"
	"fmt"
	"slices"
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
			return cannot("whether another box or a kiln by hand runs as this user cannot be told", err)
		case !alone:
			s.note("procsweep: no sweep without a record: this kiln does not run under the only box unit of its user")
			return nil
		}
	}
	var engine int
	if s.engine != nil {
		pid, pinned, err := s.engine(ctx)
		switch {
		case err != nil:
			return cannot("the process serving the pinned engine's socket cannot be read", err)
		case pinned && end:
			// Nothing ties the engine to what a run cannot replace: its
			// socket is in the box user's home, where a run can serve its
			// own, and its program is one a run can start too.
			return fmt.Errorf("%w: procsweep: %s=end does not run with a docker engine pinned: the engine's "+
				"processes cannot be told from a listener a run put on its socket; nothing was ended. "+
				"Unset it (observe), or run the box without an engine", ports.ErrRunLeftovers, UnrecordedVar)
		case pinned:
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
	procs, err := s.list()
	if err != nil {
		return cannot("the processes cannot be listed", err)
	}
	if engine != 0 && !slices.ContainsFunc(procs, func(p Proc) bool { return p.PID == engine }) {
		return cannot("the process serving the pinned engine's socket is not in the listing", fmt.Errorf("pid %d", engine))
	}
	s.noteSpared(procs, engine, system)
	pick := func(procs []Proc) []Proc { return unkept(procs, s.Self, s.UID, engine, system) }
	if !end {
		for _, p := range s.scoped(pick(procs)) {
			s.note("procsweep: a sweep without a record would end this process (observe mode)",
				"pid", p.PID, "name", p.Name, "start", stamp(p.Start), "why", whyLeftover(p, procs))
		}
		return nil
	}
	ended := len(s.scoped(pick(procs))) > 0
	run := &runSweep{s: s, pick: pick}
	if err := run.sweep(ctx); err != nil {
		return fmt.Errorf("%w: %w; stop them, and the next trusted run sweeps again", ports.ErrRunLeftovers, err)
	}
	if ended {
		// What it ended could have registered a job before its end.
		if err := s.noneScheduled(ctx); err != nil {
			return fmt.Errorf("%w: %w", ports.ErrRunLeftovers, err)
		}
	}
	return nil
}

// noteSpared logs what the sweep without a record spares as the engine's
// tree and as the system's agents, so the days of observing show it.
func (s *Sweeper) noteSpared(procs []Proc, engine int, system map[int]bool) {
	byPID := make(map[int]Proc, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	root := engineRoot(byPID, engine, s.UID)
	for _, p := range procs {
		if p.UID != s.UID || p.PID <= 1 {
			continue
		}
		switch {
		case root != 0 && reaches(p, byPID, map[int]bool{root: true}):
			s.note("procsweep: the sweep without a record spares this process as the engine's",
				"pid", p.PID, "name", p.Name, "start", stamp(p.Start), "root", root)
		case len(system) > 0 && reaches(p, byPID, system):
			s.note("procsweep: the sweep without a record spares this process as a system agent's",
				"pid", p.PID, "name", p.Name, "start", stamp(p.Start))
		}
	}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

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
	if root := engineRoot(byPID, engine, uid); root != 0 {
		roots[root] = true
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

// engineRoot is the root of the engine's tree: the oldest ancestor of the
// process serving its socket below launchd that is uid's. 0 for none.
func engineRoot(byPID map[int]Proc, engine, uid int) int {
	p, ok := byPID[engine]
	if !ok || engine <= 1 {
		return 0
	}
	seen := map[int]bool{p.PID: true}
	for {
		parent, ok := byPID[p.PPID]
		if !ok || parent.PID <= 1 || parent.UID != uid || seen[parent.PID] {
			return p.PID
		}
		seen[parent.PID] = true
		p = parent
	}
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
