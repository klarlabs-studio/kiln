// Package procsweep stops the processes a run without secrets leaves behind
// outside its process group (#237).
//
// Every command kiln starts runs in its own process group, and the group is
// killed when the command ends. A process that calls setsid() or setpgid()
// leaves the group, so the kill never reaches it, and it can rewrite the
// clone or a tool on PATH after the git and tool guards compared. Nothing a
// process cannot shed marks it as the run's on macOS: kqueue's NOTE_TRACK is
// unsupported, and an unprivileged process cannot start an audit session.
// The uid is the one boundary: on a box with its own user (ADR 0015) every
// process of that user is the box's, so one that started during the run and
// hangs off launchd rather than kiln or anything older is the run's leftover.
//
// On Linux, Landlock keeps a run without secrets off .git and PATH, and every
// descendant inherits that domain; a leftover cannot do this harm there.
package procsweep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
)

// Proc is one process as a listing gives it.
type Proc struct {
	PID, PPID, UID int
	Start          time.Time
	Name           string
}

// firstLoginUID is where macOS login accounts start. A box user (ADR 0015)
// is a system account below it.
const firstLoginUID = 500

// maxRounds bounds a sweep: each round stops what the last listing named and
// lists again. A leftover that keeps coming back (a respawning launchd job)
// is not proved gone, and the record keeps trusted runs out.
const maxRounds = 20

// Sweeper implements ports.ProcessSweeper.
type Sweeper struct {
	// Dir holds one record per repository whose run without secrets began
	// and was not yet proved clean.
	Dir string
	// UID is the box user's; Self is this kiln's pid.
	UID, Self int
	// GOOS decides whether this box can sweep at all.
	GOOS string
	// Scope, when set, narrows what a sweep may stop to the processes it
	// names. Only tests set it, so a real sweep on a developer's machine
	// cannot reach anything but the processes the test started.
	Scope func(Proc) bool
	// Shared is a user other boxes run as too (KILN_SHARED_USER=1).
	Shared bool
	// Held says whether this process holds the user's run lock.
	Held func() bool

	list func() ([]Proc, error)
	kill func(pid int, sig syscall.Signal) error
	now  func() time.Time
	// scheduled names what the box user has scheduled to run later
	// (jobLister). Nil schedules nothing (tests).
	scheduled func(ctx context.Context) ([]string, error)
	// boot is when the machine booted. Nil, or an error, never skips a
	// sweep.
	boot func() (time.Time, error)
	// Unrecorded is what the sweep without a record does: observe (log)
	// or end. Only the box's unit sets it (KILN_SWEEP_UNRECORDED).
	Unrecorded UnrecordedMode
	// Note logs one line of what the sweep without a record saw. Nil logs
	// nothing.
	Note func(msg string, kv ...any)
	// engine is the pid serving the pinned engine's socket, and whether an
	// engine is pinned at all.
	engine func(ctx context.Context) (pid int, pinned bool, err error)
	// system is the pids of the system's own agents in the box user's
	// launchd domain.
	system func(ctx context.Context) (map[int]bool, error)
	// alone says whether no other box unit runs as this user. A box alone
	// on its user sweeps without a record only when it is so.
	alone func(ctx context.Context) (bool, error)
}

// New builds the sweeper for this process, its records in dir.
func New(dir string) *Sweeper {
	return &Sweeper{
		Dir: dir, UID: os.Getuid(), Self: os.Getpid(), GOOS: runtime.GOOS,
		list: listProcs, kill: syscall.Kill, now: time.Now,
		scheduled: jobLister{Runner: execx.NewSystem(), UID: os.Getuid(), rootOwned: rootOwned}.jobs,
		boot:      bootTime,
	}
}

// noneScheduled says why the box user's scheduled jobs keep trusted runs
// out, or nil when it has none (#237 review): a crontab entry or a launchd
// job fires after a sweep proved the box clean, so no sweep covers it.
func (s *Sweeper) noneScheduled(ctx context.Context) error {
	if s.scheduled == nil {
		return nil
	}
	jobs, err := s.scheduled(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("procsweep: cannot tell whether the box user scheduled anything: %w", err)
	case len(jobs) > 0:
		return fmt.Errorf("procsweep: the box user has scheduled work that would run after any sweep: %s; "+
			"remove it (crontab -r, atrm, launchctl bootout) as the box user, and add it to /usr/lib/cron/cron.deny",
			strings.Join(jobs, "; "))
	}
	return nil
}

// available says why this box cannot sweep, or nil.
func (s *Sweeper) available() error {
	switch {
	case s.GOOS != "darwin":
		return fmt.Errorf("%w: only macOS needs it (Landlock confines a run without secrets on Linux)", ports.ErrSweepUnavailable)
	case s.Scope != nil:
		return nil
	case s.UID <= 0 || s.UID >= firstLoginUID:
		return fmt.Errorf("%w: the box runs as uid %d, a login account, and a sweep by uid would stop its other processes",
			ports.ErrSweepUnavailable, s.UID)
	}
	return nil
}

// ErrSweepWithoutLock is a sweep asked for on a shared user by a process
// that does not hold the user's run lock.
var ErrSweepWithoutLock = errors.New("procsweep: on a user other boxes run as too, " +
	"only a run holding the user's run lock sweeps")

// locked refuses a sweep on a shared user by a process without the user's
// run lock: inside it no other run of the user is alive, outside it the
// sweep could stop a sibling's work.
func (s *Sweeper) locked() error {
	if s.Shared && (s.Held == nil || !s.Held()) {
		return ErrSweepWithoutLock
	}
	return nil
}

// record is what a pending sweep keeps on disk.
type record struct {
	Repo  string    `json:"repo"`
	Start time.Time `json:"start"`
}

// Begin implements ports.ProcessSweeper. The record is written before the
// run starts, so a kiln that dies mid-run leaves it for the next trusted run.
func (s *Sweeper) Begin(_ context.Context, repoDir string) (ports.RunSweep, error) {
	if err := s.available(); err != nil {
		return nil, err
	}
	if err := s.locked(); err != nil {
		return nil, err
	}
	// A second early: the kernel's start time and this clock are read apart.
	start := s.now().Add(-time.Second)
	path := s.recordPath(repoDir)
	if prior, err := readRecord(path); err == nil && prior.Start.Before(start) {
		// An earlier run's record not yet proved clean: keep its start, so
		// this sweep covers that run too.
		start = prior.Start
	}
	if err := writeRecord(path, record{Repo: repoDir, Start: start}); err != nil {
		return nil, fmt.Errorf("procsweep: %w", err)
	}
	return &runSweep{s: s, path: path, start: start}, nil
}

// Clean implements ports.ProcessSweeper: the sweep a record left pending,
// from its run's start, then the box user's scheduled jobs.
//
// Without a record it sweeps nothing (#237 re-review). Boxes share the box
// uid by default (ADR 0015), and every box's kiln and the box user's docker
// VM hang off launchd: a sweep from anything but a run's own start stops
// them, again after every restart. So a run that deletes its own record
// escapes the sweep, a residual docs/isolation.md lists. A record from
// before the machine booted names a run nothing of which is alive: it goes
// unswept.
func (s *Sweeper) Clean(ctx context.Context, repoDir string) error {
	if err := s.available(); err != nil {
		return nil //nolint:nilerr // a box that cannot sweep refuses nothing; Begin says so on every run
	}
	if err := s.locked(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrRunLeftovers, err)
	}
	if err := s.cleanRecorded(ctx, repoDir); err != nil {
		return err
	}
	return s.unrecorded(ctx)
}

// cleanRecorded is the sweep the pending records ask for.
func (s *Sweeper) cleanRecorded(ctx context.Context, repoDir string) error {
	if s.Shared {
		return s.cleanAll(ctx)
	}
	path := s.recordPath(repoDir)
	rec, err := readRecord(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("%w: its sweep record %s cannot be read: %w", ports.ErrRunLeftovers, path, err)
	case s.bootedSince(rec.Start):
		// The recorded run died with the machine: nothing of it is alive,
		// and every box's kiln and the docker VM started after it (#237
		// final review).
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: procsweep: %w", ports.ErrRunLeftovers, err)
		}
	default:
		run := &runSweep{s: s, path: path, start: rec.Start}
		if err := run.sweep(ctx); err != nil {
			return fmt.Errorf("%w: %w; stop them, and the next trusted run sweeps again", ports.ErrRunLeftovers, err)
		}
		if err := s.noneScheduled(ctx); err != nil {
			return fmt.Errorf("%w: %w", ports.ErrRunLeftovers, err)
		}
		// Again: a job that fired during the check started what neither
		// saw (#292 review).
		if err := run.sweep(ctx); err != nil {
			return fmt.Errorf("%w: %w; stop them, and the next trusted run sweeps again", ports.ErrRunLeftovers, err)
		}
		return nil
	}
	if err := s.noneScheduled(ctx); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrRunLeftovers, err)
	}
	return nil
}

// bootedSince says whether the machine booted after start, so no process
// of a run that began then can still be alive. A boot time kiln cannot read
// says no.
func (s *Sweeper) bootedSince(start time.Time) bool {
	if s.boot == nil {
		return false
	}
	booted, err := s.boot()
	return err == nil && !booted.IsZero() && start.Before(booted)
}

type runSweep struct {
	s     *Sweeper
	path  string
	start time.Time
	// pick, when set, replaces the rule from start: the sweep without a
	// record's. path is then empty.
	pick func([]Proc) []Proc
}

// Finish implements ports.RunSweep: the sweep, then the box user's
// scheduled jobs, which no sweep stops, then the sweep again: a job that
// fired between the two started what neither saw (#292 review).
func (r *runSweep) Finish(ctx context.Context) error {
	if err := r.s.locked(); err != nil {
		return err
	}
	if err := r.sweep(ctx); err != nil {
		return err
	}
	if err := r.s.noneScheduled(ctx); err != nil {
		return err
	}
	return r.sweep(ctx)
}

// sweep stops every leftover, and lists again, until a listing shows none. Each round stops them all first (SIGSTOP), so none
// forks while the others are killed.
//
// A pid can be reused between the listing and the signal: the leftover
// exits, and another process of the box user gets its pid. So a stopped
// pid is killed only when a fresh listing still shows the same process
// (the same start and uid), which a stopped process cannot stop being; any
// other is continued (SIGCONT) and judged again in the next round.
func (r *runSweep) sweep(ctx context.Context) error {
	var left []Proc
	for round := range maxRounds {
		procs, err := r.s.list()
		if err != nil {
			return fmt.Errorf("procsweep: cannot list processes: %w", err)
		}
		if r.pick != nil {
			left = r.s.scoped(r.pick(procs))
		} else {
			left = r.s.scoped(leftovers(procs, r.s.Self, r.s.UID, r.start))
		}
		if len(left) == 0 {
			if r.path == "" {
				return nil
			}
			if err := os.Remove(r.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("procsweep: %w", err)
			}
			return nil
		}
		for _, p := range left {
			_ = r.s.kill(p.PID, syscall.SIGSTOP)
		}
		now, err := r.s.list()
		if err != nil {
			return fmt.Errorf("procsweep: cannot list processes: %w", err)
		}
		still := make(map[int]Proc, len(now))
		for _, p := range now {
			still[p.PID] = p
		}
		for _, p := range left {
			cur, ok := still[p.PID]
			switch {
			case !ok:
				// Gone between the two listings.
			case cur.UID == p.UID && cur.Start.Equal(p.Start):
				_ = r.s.kill(p.PID, syscall.SIGKILL)
			default:
				_ = r.s.kill(p.PID, syscall.SIGCONT)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(round+1) * 10 * time.Millisecond):
		}
	}
	names := make([]string, len(left))
	for i, p := range left {
		names[i] = fmt.Sprintf("%d (%s)", p.PID, p.Name)
	}
	return fmt.Errorf("procsweep: still running after %d rounds: %s", maxRounds, strings.Join(names, ", "))
}

func (s *Sweeper) scoped(procs []Proc) []Proc {
	if s.Scope == nil {
		return procs
	}
	var out []Proc
	for _, p := range procs {
		if s.Scope(p) {
			out = append(out, p)
		}
	}
	return out
}

// leftovers are the processes of uid that started at or after start and
// whose parent chain reaches launchd (or breaks) before it reaches self or a
// process of uid older than start. kiln's own work hangs off kiln; another
// box's kiln and the box user's docker VM are older than the run; a process
// that left its group is reparented to launchd when its parent exits.
func leftovers(procs []Proc, self, uid int, start time.Time) []Proc {
	byPID := make(map[int]Proc, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	var out []Proc
	for _, p := range procs {
		if p.UID != uid || p.PID == self || p.PID <= 1 || p.Start.Before(start) {
			continue
		}
		if !heldByOlder(p, byPID, self, uid, start) {
			out = append(out, p)
		}
	}
	return out
}

// heldByOlder walks p's parents: true at self or a process of uid older
// than start, false at launchd, a missing parent or a loop. An older process
// of another user holds nothing (#237 review): a child the running cron or
// sshd forked for the box user during the run is the run's, not the box's.
func heldByOlder(p Proc, byPID map[int]Proc, self, uid int, start time.Time) bool {
	seen := map[int]bool{p.PID: true}
	for pid := p.PPID; ; {
		switch {
		case pid == self:
			return true
		case pid <= 1, seen[pid]:
			return false
		}
		seen[pid] = true
		parent, ok := byPID[pid]
		if !ok {
			return false
		}
		if parent.UID == uid && parent.Start.Before(start) {
			return true
		}
		pid = parent.PPID
	}
}

func (s *Sweeper) recordPath(repoDir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(repoDir)))
	return filepath.Join(s.Dir, hex.EncodeToString(sum[:8])+".json")
}

func readRecord(path string) (record, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // kiln's own record, under its cache
	if err != nil {
		return record{}, err
	}
	var r record
	if err := json.Unmarshal(raw, &r); err != nil {
		return record{}, err
	}
	return r, nil
}

// writeRecord replaces path atomically: a temporary file beside it, synced
// and renamed, never written through a link.
func writeRecord(path string, r record) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Box is what boot knows about this box that its sweeper needs.
type Box struct {
	// Shared is a user other boxes run as too (KILN_SHARED_USER=1).
	Shared bool
	// EngineHost is the docker engine the box's unit pinned, as DOCKER_HOST
	// takes it; empty for none. EngineUnresolved says why kiln cannot tell
	// which engine that is.
	EngineHost, EngineUnresolved string
	// Unrecorded is what the sweep without a record does (UnrecordedVar).
	Unrecorded UnrecordedMode
	// Note logs what the sweep without a record saw.
	Note func(msg string, kv ...any)
}

// ForThisBox is the sweeper this process can use: one with its records
// under the box user's cache on a macOS box with its own user, one that
// says it cannot sweep (and touches nothing) on a macOS box running as a
// login account, and nil elsewhere, where Landlock confines the leftovers.
//
// A shared user sweeps only inside the user's run lock, and a trusted start
// sweeps every pending record. Every trusted start also sweeps without a
// record, observing unless the box's unit says to end (UnrecordedVar).
func ForThisBox(box Box) ports.ProcessSweeper {
	if runtime.GOOS != "darwin" {
		return nil
	}
	s := New("")
	if err := s.available(); err != nil {
		return unavailable{err: err}
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return unavailable{err: fmt.Errorf("%w: no cache directory for its records: %w", ports.ErrSweepUnavailable, err)}
	}
	s.Dir = filepath.Join(base, "kiln", "sweep")
	s.Shared, s.Held = box.Shared, lock.UserLockHeld
	s.Unrecorded, s.Note = box.Unrecorded, box.Note
	s.engine = func(ctx context.Context) (int, bool, error) {
		return enginePeer(ctx, box.EngineHost, box.EngineUnresolved)
	}
	s.system = jobLister{Runner: execx.NewSystem(), UID: s.UID, rootOwned: rootOwned}.systemAgents
	own := ownUnit(os.Getenv, os.Getppid())
	s.alone = func(ctx context.Context) (bool, error) {
		return aloneIn(ctx, "/Library/LaunchDaemons", s.UID, own, plutilUser(execx.NewSystem()), lookupUID)
	}
	return s
}

// enginePeer is the pid serving the pinned engine's socket, and whether an
// engine is pinned.
func enginePeer(ctx context.Context, host, unresolved string) (int, bool, error) {
	switch {
	case unresolved != "":
		return 0, true, errors.New(unresolved)
	case host == "":
		return 0, false, nil
	}
	path, ok := strings.CutPrefix(host, "unix://")
	if !ok {
		return 0, true, fmt.Errorf("the pinned engine %s is not a unix socket", host)
	}
	pid, err := socketPeer(ctx, path)
	return pid, true, err
}

// unavailable is a box that cannot sweep: every run says so, and nothing is
// recorded or refused.
type unavailable struct{ err error }

func (u unavailable) Begin(context.Context, string) (ports.RunSweep, error) { return nil, u.err }
func (unavailable) Clean(context.Context, string) error                     { return nil }

// cleanAll is Clean on a shared user: the sweep from the earliest pending
// record of any box of the user. Inside the user's run lock no other run of
// the user is alive, so every record names a run that died, whichever box
// it was: a trusted run sweeps what it left before anything is compared.
func (s *Sweeper) cleanAll(ctx context.Context) error {
	paths, err := filepath.Glob(filepath.Join(s.Dir, "*.json"))
	if err != nil {
		return fmt.Errorf("%w: procsweep: %w", ports.ErrRunLeftovers, err)
	}
	var first string
	var start time.Time
	var rest []string
	for _, path := range paths {
		rec, err := readRecord(path)
		switch {
		case err != nil:
			return fmt.Errorf("%w: its sweep record %s cannot be read: %w", ports.ErrRunLeftovers, path, err)
		case s.bootedSince(rec.Start):
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%w: procsweep: %w", ports.ErrRunLeftovers, err)
			}
			continue
		}
		if first == "" || rec.Start.Before(start) {
			if first != "" {
				rest = append(rest, first)
			}
			first, start = path, rec.Start
		} else {
			rest = append(rest, path)
		}
	}
	if first != "" {
		run := &runSweep{s: s, path: first, start: start}
		if err := run.sweep(ctx); err != nil {
			return fmt.Errorf("%w: %w; stop them, and the next trusted run sweeps again", ports.ErrRunLeftovers, err)
		}
	}
	if err := s.noneScheduled(ctx); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrRunLeftovers, err)
	}
	if first != "" {
		run := &runSweep{s: s, path: first, start: start}
		if err := run.sweep(ctx); err != nil {
			return fmt.Errorf("%w: %w; stop them, and the next trusted run sweeps again", ports.ErrRunLeftovers, err)
		}
	}
	// The earliest record's sweep covered every later run's start too.
	for _, path := range rest {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: procsweep: %w", ports.ErrRunLeftovers, err)
		}
	}
	return nil
}
