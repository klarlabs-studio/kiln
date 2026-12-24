package lock

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

func TestThePublishLockHasOneHolderAndNamesIt(t *testing.T) {
	p := NewPublishLock(t.TempDir())
	held, err := p.TryTake("box-a publish")
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.TryTake("box-b start checks")
	if !errors.Is(err, ports.ErrPublishRunning) || !errors.Is(err, ports.ErrNoBuildSlot) {
		t.Fatalf("a second take = %v, want ErrPublishRunning, a busy slot to admission", err)
	}
	if !strings.Contains(err.Error(), "box-a publish") {
		t.Errorf("the refusal should name the holder: %v", err)
	}
	must(t, held.Release())
	again, err := p.TryTake("box-b start checks")
	if err != nil {
		t.Fatalf("a released lock was not free: %v", err)
	}
	must(t, again.Release())
}

func TestAPublishWaitsForTheLock(t *testing.T) {
	p := NewPublishLock(t.TempDir())
	held, err := p.TryTake("box-a start checks")
	if err != nil {
		t.Fatal(err)
	}
	told := 0
	go func() { time.Sleep(100 * time.Millisecond); _ = held.Release() }()
	got, err := p.Take(t.Context(), "box-b publish", 10*time.Millisecond, func(error) { told++ })
	if err != nil {
		t.Fatalf("Take = %v, want the lock once it was given back", err)
	}
	must(t, got.Release())
	if told != 1 {
		t.Errorf("the wait was told %d times, want once", told)
	}

	publishing, err := p.TryTake("box-a publish")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = publishing.Release() }()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := p.Take(ctx, "box-b publish", 10*time.Millisecond, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a wait whose context ended = %v, want its error", err)
	}
}
