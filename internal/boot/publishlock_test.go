package boot

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/admission"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/publish"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// Two boxes of one user, unmarked, sharing the machine's slots: while one
// box's publish keeps its builder, the other's trusted run waits in line
// and is deferred with its place kept, never refused; once the publish has
// removed its builder, the run is admitted, holding the lock for its start
// checks.
func TestATrustedRunWaitsInLineWhileASiblingPublishes(t *testing.T) {
	env := envconfig.Env{SlotDir: t.TempDir(), MaxParallel: 2}

	// Box A publishes: its publisher takes the lock boot gave it.
	a, ok := buildPublisher(env, execx.NewFake(), obs.Discard(), remoteref.Remote{}, worktree.Filters{}).(*publish.Docker)
	if !ok || a.PublishLock == nil {
		t.Fatal("box A's publisher has no publish lock")
	}
	publishing, err := a.PublishLock.Take(t.Context(), "box-a publish", time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Box B's trusted run asks for a slot: one is free, the lock is not.
	b := (&Deps{Env: env, Log: obs.Discard()}).Admission(nil, 30*time.Millisecond)
	entry := ports.QueueEntry{Holder: "box-b tick", Repo: "o/b", Ref: "refs/heads/main", SHA: "abc123", Fetched: true}
	_, err = b.Admit(t.Context(), entry)
	var d *admission.Deferral
	if !errors.As(err, &d) || !d.Kept || !errors.Is(err, ports.ErrPublishRunning) {
		t.Fatalf("box B = %v, want a deferral for the publish lock that keeps its place", err)
	}

	must(t, publishing.Release())
	slot, err := b.Admit(t.Context(), entry)
	if err != nil {
		t.Fatalf("box B after the publish = %v, want admitted", err)
	}
	defer func() { _ = slot.Release() }()
	if sc, ok := slot.(ports.StartChecks); !ok || !sc.HoldsPublishLock() {
		t.Error("box B was admitted without the lock for its start checks")
	}
	if _, err := a.PublishLock.Take(cancelled(t), "box-a publish", time.Millisecond, nil); err == nil {
		t.Error("box A took the lock during box B's start checks")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// cancelled is a context that ends almost at once: a Take on it returns
// whether the lock was free at the first look.
func cancelled(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}
