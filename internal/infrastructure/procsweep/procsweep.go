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

	list func() ([]Proc, error)
	kill func(pid int, sig syscall.Signal) error
	now  func() time.Time
}

// New builds the sweeper for this process, its records in dir.
func New(dir string) *Sweeper {
	return &Sweeper{
		Dir: dir, UID: os.Getuid(), Self: os.Getpid(), GOOS: runtime.GOOS,
		list: listProcs, kill: syscall.Kill, now: time.Now,
	}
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

// Clean implements ports.ProcessSweeper.
func (s *Sweeper) Clean(ctx context.Context, repoDir string) error {
	path := s.recordPath(repoDir)
	rec, err := readRecord(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("%w: its sweep record %s cannot be read: %w", ports.ErrRunLeftovers, path, err)
	}
	if err := (&runSweep{s: s, path: path, start: rec.Start}).Finish(ctx); err != nil {
		return fmt.Errorf("%w: %w; stop them, and the next trusted run sweeps again", ports.ErrRunLeftovers, err)
	}
	return nil
}

type runSweep struct {
	s     *Sweeper
	path  string
	start time.Time
}

// Finish implements ports.RunSweep: stop every leftover, list again, until
// a listing shows none. Each round stops them all first (SIGSTOP), so none
// forks while the others are killed.
func (r *runSweep) Finish(ctx context.Context) error {
	var left []Proc
	for round := range maxRounds {
		procs, err := r.s.list()
		if err != nil {
			return fmt.Errorf("procsweep: cannot list processes: %w", err)
		}
		left = r.s.scoped(leftovers(procs, r.s.Self, r.s.UID, r.start))
		if len(left) == 0 {
			if err := os.Remove(r.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("procsweep: %w", err)
			}
			return nil
		}
		for _, p := range left {
			_ = r.s.kill(p.PID, syscall.SIGSTOP)
		}
		for _, p := range left {
			_ = r.s.kill(p.PID, syscall.SIGKILL)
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
// process older than start. kiln's own work hangs off kiln; another box's
// kiln and the box user's docker VM are older than the run; a process that
// left its group is reparented to launchd when its parent exits.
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
		if !heldByOlder(p, byPID, self, start) {
			out = append(out, p)
		}
	}
	return out
}

// heldByOlder walks p's parents: true at self or a process older than
// start, false at launchd, a missing parent or a loop.
func heldByOlder(p Proc, byPID map[int]Proc, self int, start time.Time) bool {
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
		if parent.Start.Before(start) {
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

// ForThisBox is the sweeper this process can use: one with its records
// under the box user's cache on a macOS box with its own user, one that
// says it cannot sweep (and touches nothing) on a macOS box running as a
// login account, and nil elsewhere, where Landlock confines the leftovers.
func ForThisBox() ports.ProcessSweeper {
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
	return s
}

// unavailable is a box that cannot sweep: every run says so, and nothing is
// recorded or refused.
type unavailable struct{ err error }

func (u unavailable) Begin(context.Context, string) (ports.RunSweep, error) { return nil, u.err }
func (unavailable) Clean(context.Context, string) error                     { return nil }
