package engine

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// steps records the start of a run, in order.
type steps struct{ seen []string }

func (s *steps) add(step string) { s.seen = append(s.seen, step) }

// lockedSlot is a slot admitted with the publish lock.
type lockedSlot struct {
	s    *steps
	held bool
}

func (l *lockedSlot) Release() error         { return nil }
func (l *lockedSlot) HoldsPublishLock() bool { return l.held }
func (l *lockedSlot) EndStartChecks() {
	if l.held {
		l.s.add("lock given back")
	}
	l.held = false
}

type orderedContainers struct {
	s   *steps
	err error
}

func (c *orderedContainers) Clean(context.Context, string) error {
	c.s.add("guard")
	return c.err
}

type orderedBuilders struct{ s *steps }

func (b *orderedBuilders) RemoveAll(context.Context) error {
	b.s.add("leftover builders removed")
	return nil
}

func lockedRun(t *testing.T, held bool, event isolation.Event, fork bool, ref string, guardErr error) (*steps, *harness, error) {
	t.Helper()
	h := newHarness(t)
	s := &steps{}
	h.engine.Containers = &orderedContainers{s: s, err: guardErr}
	h.engine.Builders = &orderedBuilders{s: s}
	r := req(t, event, fork, ref)
	r.Slot = &lockedSlot{s: s, held: held}
	_, err := h.engine.Execute(t.Context(), r)
	return s, h, err
}

// A trusted run holds the publish lock for its start checks: it removes
// what crashed publishes left before the container guard compares (no
// publish can be live while it holds the lock), then gives the lock back
// before its work, so a publish can take it.
func TestATrustedRunRemovesLeftoverBuildersInsideTheLockThenGivesItBack(t *testing.T) {
	s, h, err := lockedRun(t, true, isolation.EventPush, false, "refs/heads/main", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"leftover builders removed", "guard", "lock given back"}
	if !slices.Equal(s.seen, want) {
		t.Errorf("start = %q, want %q", s.seen, want)
	}
	if h.proved != 1 {
		t.Errorf("proved %d times, want once", h.proved)
	}
}

// Without the lock a publish may be live: its builder is not a leftover,
// and the run removes none.
func TestWithoutThePublishLockNoBuilderIsRemoved(t *testing.T) {
	s, _, err := lockedRun(t, false, isolation.EventPush, false, "refs/heads/main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.seen, []string{"guard"}) {
		t.Errorf("start = %q, want the guard alone", s.seen)
	}
}

// A refused start gives the lock back too, and a run without secrets has no
// checks to hold it for.
func TestTheLockGoesBackAfterARefusalAndAtOnceForAnUntrustedRun(t *testing.T) {
	s, _, err := lockedRun(t, true, isolation.EventPush, false, "refs/heads/main",
		fmt.Errorf("%w: a container", ports.ErrContainerRunning))
	if err == nil || !slices.Contains(s.seen, "lock given back") {
		t.Errorf("refused start = %v, %q: the lock was kept", err, s.seen)
	}
	s, _, err = lockedRun(t, true, isolation.EventPullRequest, true, "refs/pull/1/head", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.seen, []string{"lock given back"}) {
		t.Errorf("untrusted start = %q, want the lock given back and nothing else", s.seen)
	}
}
