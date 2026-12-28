package lock

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

func newTestSlots(t *testing.T, n int) *Slots {
	t.Helper()
	return NewSlots(t.TempDir(), n)
}

func TestSlotsGrantUpToTheLimit(t *testing.T) {
	s := newTestSlots(t, 2)

	a, err := s.TryAcquire("kiln watch a")
	if err != nil {
		t.Fatalf("first slot: %v", err)
	}
	b, err := s.TryAcquire("kiln watch b")
	if err != nil {
		t.Fatalf("second slot: %v", err)
	}
	if _, err := s.TryAcquire("kiln watch c"); !errors.Is(err, ports.ErrNoBuildSlot) {
		t.Fatalf("third acquire = %v, want ErrNoBuildSlot", err)
	}

	_ = a.Release()
	c, err := s.TryAcquire("kiln watch c")
	if err != nil {
		t.Fatalf("a released slot was not reusable: %v", err)
	}
	_ = b.Release()
	_ = c.Release()
}

func TestABusyMachineNamesWhoHoldsTheSlots(t *testing.T) {
	s := newTestSlots(t, 1)
	held, err := s.TryAcquire("kiln watch /boxes/api")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()

	_, err = s.TryAcquire("kiln watch /boxes/web")
	if err == nil || !strings.Contains(err.Error(), "/boxes/api") {
		t.Errorf("err = %v, want it to name the holder", err)
	}
}

func TestProbeSaysWhetherASlotIsFreeAndKeepsNone(t *testing.T) {
	s := newTestSlots(t, 1)
	if err := s.Probe(); err != nil {
		t.Fatalf("a never-used machine probed busy: %v", err)
	}
	held, err := s.TryAcquire("kiln watch /boxes/api")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Probe(); !errors.Is(err, ports.ErrNoBuildSlot) || !strings.Contains(err.Error(), "/boxes/api") {
		t.Errorf("Probe on a full machine = %v, want ErrNoBuildSlot naming the holder", err)
	}
	// The probe left the holder record alone.
	if h := ReadHolder(filepath.Join(s.dir, "0")); !strings.Contains(h.Command, "/boxes/api") {
		t.Errorf("holder after a probe = %+v", h)
	}
	_ = held.Release()
	if err := s.Probe(); err != nil {
		t.Errorf("a released slot probed busy: %v", err)
	}
	// And kept nothing: the slot is still there to take.
	again, err := s.TryAcquire("kiln watch /boxes/web")
	if err != nil {
		t.Fatalf("a probe kept the slot: %v", err)
	}
	_ = again.Release()
}

func TestZeroSlotsMeansUnlimited(t *testing.T) {
	s := newTestSlots(t, 0)

	for i := range 20 {
		if _, err := s.TryAcquire("kiln run"); err != nil {
			t.Fatalf("acquire %d with no limit: %v", i, err)
		}
	}
}

// The reason for flock: a box agent that is killed mid-build must give its
// slot back without anybody deleting a file.
func TestASlotHeldByADeadProcessIsFreed(t *testing.T) {
	s := newTestSlots(t, 1)

	held := make(chan struct{})
	cmd := holderSubprocess(t, filepath.Join(s.dir, "0"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait(); close(held) }()
	waitUntilHeld(t, filepath.Join(s.dir, "0"))

	if _, err := s.TryAcquire("probe"); !errors.Is(err, ports.ErrNoBuildSlot) {
		t.Fatalf("another process's slot was granted: %v", err)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-held

	got, err := s.TryAcquire("after the crash")
	if err != nil {
		t.Fatalf("the slot survived its holder: %v", err)
	}
	_ = got.Release()
}

func TestDefaultSlotDirIsMachineWide(t *testing.T) {
	dir := DefaultSlotDir()
	if !filepath.IsAbs(dir) {
		t.Errorf("DefaultSlotDir = %q, want an absolute path", dir)
	}
	if !strings.Contains(dir, "kiln") {
		t.Errorf("DefaultSlotDir = %q, want it under a kiln directory", dir)
	}
}

// #414: another slot taken moments ago, and still held, is a fresh start;
// the own slot, a released one, or one taken long ago is not.
func TestStartedWithinSeesOnlyAnotherFreshHeldSlot(t *testing.T) {
	s := NewSlots(t.TempDir(), 2)
	first, err := s.TryAcquire("kiln watch /boxes/a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.TryAcquire("kiln watch /boxes/b")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if !s.StartedWithin(second, time.Minute, now) {
		t.Error("another slot taken moments ago is no fresh start")
	}
	if s.StartedWithin(second, time.Minute, now.Add(2*time.Minute)) {
		t.Error("a slot taken two minutes ago counts as fresh")
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	if s.StartedWithin(second, time.Minute, now) {
		t.Error("a released slot counts as a fresh start")
	}
	_ = second.Release()
}

// The tools-rerun turn is one holder's at a time, across the boxes that
// share the slot directory.
func TestTheToolsRerunTurnIsOneAtATime(t *testing.T) {
	dir := t.TempDir()
	held, err := NewToolsRerunTurn(dir).TryTake("kiln watch /boxes/a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewToolsRerunTurn(dir).TryTake("kiln watch /boxes/b"); !errors.Is(err, ports.ErrNoBuildSlot) {
		t.Errorf("err = %v, want the turn held", err)
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	again, err := NewToolsRerunTurn(dir).TryTake("kiln watch /boxes/b")
	if err != nil {
		t.Fatalf("the turn given back can't be taken: %v", err)
	}
	_ = again.Release()
}
