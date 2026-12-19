package engine

import (
	"context"
	"errors"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// order records, across the sweeper and the guard, what happened when.
type order struct{ events []string }

type sweeper struct {
	o                   *order
	beginErr, finishErr error
	cleanErr            error
	begun, cleaned      int
}

func (s *sweeper) Begin(context.Context, string) (ports.RunSweep, error) {
	s.begun++
	s.o.events = append(s.o.events, "sweep begin")
	if s.beginErr != nil {
		return nil, s.beginErr
	}
	return s, nil
}

func (s *sweeper) Finish(context.Context) error {
	s.o.events = append(s.o.events, "sweep finish")
	return s.finishErr
}

func (s *sweeper) Clean(context.Context, string) error {
	s.cleaned++
	s.o.events = append(s.o.events, "sweep clean")
	return s.cleanErr
}

type orderedGuard struct {
	guard
	o *order
}

func (g *orderedGuard) Watch(ctx context.Context, dir string) (ports.GitWatch, error) {
	g.o.events = append(g.o.events, "guard watch")
	_, _ = g.guard.Watch(ctx, dir)
	return g, nil
}

func (g *orderedGuard) Finish() ([]string, error) {
	g.o.events = append(g.o.events, "guard finish")
	return g.guard.Finish()
}

// #237: what the run left behind is stopped before the guard compares, so
// nothing of the run can write after it did.
func TestTheSweepRunsBeforeTheGuardCompares(t *testing.T) {
	h := newHarness(t)
	o := &order{}
	h.engine.Sweeper = &sweeper{o: o}
	h.engine.GitGuard = &orderedGuard{o: o}

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head")); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := []string{"sweep begin", "guard watch", "sweep finish", "guard finish"}
	if !equal(o.events, want) {
		t.Errorf("events = %q, want %q", o.events, want)
	}
}

// A sweep that cannot prove the box clean fails the run, and the guard
// still compares and restores what the leftovers changed so far.
func TestARunWhoseLeftoversSurviveFails(t *testing.T) {
	h := newHarness(t)
	o := &order{}
	h.engine.Sweeper = &sweeper{o: o, finishErr: errors.New("pid 4242 still running")}
	g := &orderedGuard{o: o}
	h.engine.GitGuard = g

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head"))
	if !errors.Is(err, ports.ErrRunLeftovers) {
		t.Fatalf("err = %v, want ErrRunLeftovers", err)
	}
	if g.finished != 1 {
		t.Errorf("the guard did not compare after the failed sweep")
	}
}

// A trusted run re-sweeps first, and refuses while leftovers remain.
func TestATrustedRunRefusesWhileLeftoversRemain(t *testing.T) {
	h := newHarness(t)
	s := &sweeper{o: &order{}, cleanErr: ports.ErrRunLeftovers}
	h.engine.Sweeper = s

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if !errors.Is(err, ports.ErrRunLeftovers) || h.proved != 0 {
		t.Fatalf("err = %v, proved = %d: a trusted run started beside an untrusted run's leftovers", err, h.proved)
	}
	if s.cleaned != 1 || s.begun != 0 {
		t.Errorf("sweeper = %+v, want one clean and no sweep of its own", s)
	}
}

// A box that cannot sweep (macOS as the operator) runs as before, and says so.
func TestABoxThatCannotSweepSaysSo(t *testing.T) {
	h := newHarness(t)
	h.engine.Sweeper = &sweeper{o: &order{}, beginErr: ports.ErrSweepUnavailable}
	log := newRecordingLog()
	h.engine.Log = log

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head")); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(log.find("processes this untrusted run leaves outside its process group are not swept")) != 1 {
		t.Errorf("the box did not say it cannot sweep")
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
