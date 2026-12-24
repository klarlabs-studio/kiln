package admission

import (
	"errors"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// publishLock is a publish lock in memory (ports.PublishLock).
type publishLock struct {
	mu     sync.Mutex
	holder string
}

func (p *publishLock) TryTake(holder string) (ports.BuildSlot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.holder != "" {
		return nil, ports.ErrPublishRunning
	}
	p.holder = holder
	return releaseFunc(func() error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.holder = ""
		return nil
	}), nil
}

func (p *publishLock) held() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.holder != ""
}

type releaseFunc func() error

func (f releaseFunc) Release() error { return f() }

func (m *machine) holding() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.holders)
}

// A publish that runs holds the lock: a build waits in line for it without
// sitting on a slot, and its deferral is a busy machine's, never a refusal.
func TestALivePublishKeepsABuildWaitingWithoutASlot(t *testing.T) {
	m := newMachine(0.5)
	lock := &publishLock{}
	publishing, _ := lock.TryTake("box-a publish")
	defer func() { _ = publishing.Release() }()
	g := m.gate(nil)
	g.Publish, g.SlotWait = lock, 30*time.Millisecond

	_, err := g.Admit(t.Context(), entry("box-b"))
	if !errors.Is(err, ports.ErrNoBuildSlot) || !errors.Is(err, ports.ErrPublishRunning) {
		t.Fatalf("err = %v, want a deferral for the publish lock", err)
	}
	if n := m.holding(); n != 0 {
		t.Errorf("the waiting build kept %d slot(s)", n)
	}
	if len(m.started) == 0 {
		t.Error("the build never looked for a slot")
	}
}

func TestTheLockFreedWhileABuildWaitsAdmitsIt(t *testing.T) {
	m := newMachine(0.5)
	lock := &publishLock{}
	publishing, _ := lock.TryTake("box-a publish")
	g := m.gate(nil)
	g.Publish = lock
	go func() { time.Sleep(30 * time.Millisecond); _ = publishing.Release() }()

	slot, err := g.Admit(t.Context(), entry("box-b"))
	if err != nil {
		t.Fatalf("Admit = %v, want the build admitted once the publish ended", err)
	}
	defer func() { _ = slot.Release() }()
	if !lock.held() {
		t.Error("the admitted build does not hold the publish lock")
	}
}

// The run ends its start checks: the lock goes back, the build slot stays.
// Releasing the slot gives back both, the checks ended or not.
func TestEndingTheStartChecksGivesBackTheLockAndKeepsTheSlot(t *testing.T) {
	m := newMachine(0.5)
	lock := &publishLock{}
	g := m.gate(nil)
	g.Publish = lock

	slot, err := g.Admit(t.Context(), entry("box-a"))
	if err != nil {
		t.Fatal(err)
	}
	sc, ok := slot.(ports.StartChecks)
	if !ok || !sc.HoldsPublishLock() || !lock.held() {
		t.Fatalf("the admitted slot does not carry the publish lock (%T)", slot)
	}
	sc.EndStartChecks()
	sc.EndStartChecks()
	if lock.held() || sc.HoldsPublishLock() {
		t.Error("the lock outlived the start checks")
	}
	if m.holding() != 1 {
		t.Error("ending the start checks gave back the build slot")
	}
	if _, err := lock.TryTake("box-b publish"); err != nil {
		t.Errorf("another took no lock after the checks: %v", err)
	}
	_ = slot.Release()
	if m.holding() != 0 {
		t.Error("the slot outlived its release")
	}

	lock2 := &publishLock{}
	g.Publish = lock2
	slot, err = g.Admit(t.Context(), entry("box-c"))
	if err != nil {
		t.Fatal(err)
	}
	_ = slot.Release()
	if lock2.held() || m.holding() != 0 {
		t.Error("a release without the checks' end kept the lock or the slot")
	}
}
