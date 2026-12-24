package boot

import (
	"errors"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
)

func admissionFor(t *testing.T, shared bool) *Deps {
	t.Helper()
	return &Deps{Env: envconfig.Env{SlotDir: t.TempDir(), MaxParallel: 2, SharedUser: shared}}
}

// A box on a shared user (KILN_SHARED_USER=1) takes the user's run lock in
// its home: with two machine slots free, a second run of the same user is
// still deferred, naming the first.
func TestASharedUsersRunsTakeTheUserRunLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	d := admissionFor(t, true)

	first, err := d.Admission(nil, 0).Admit(t.Context(), ports.QueueEntry{Holder: "kiln watch /boxes/vorhut vorhut"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Release() }()
	_, err = d.Admission(nil, 0).Admit(t.Context(), ports.QueueEntry{Holder: "kiln watch /boxes/senat-os senat-os"})
	if !errors.Is(err, ports.ErrUserBusy) {
		t.Fatalf("second run of the user: err = %v, want ErrUserBusy", err)
	}
}

// Without the mark there is no user lock: two runs of the user take the two
// slots.
func TestAnUnsharedUserTakesNoUserRunLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	d := admissionFor(t, false)
	if d.Admission(nil, 0).User != nil {
		t.Fatal("a user lock without KILN_SHARED_USER")
	}
	for _, h := range []string{"a", "b"} {
		s, err := d.Admission(nil, time.Millisecond).Admit(t.Context(), ports.QueueEntry{Holder: h})
		if err != nil {
			t.Fatalf("%s: %v", h, err)
		}
		defer func() { _ = s.Release() }()
	}
}

// With the mark and no home, a run fails instead of building without the
// lock.
func TestASharedUserWithoutAHomeFailsTheRun(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, home := range []string{"", "relative/home"} {
		t.Setenv("HOME", home)
		_, err := admissionFor(t, true).Admission(nil, 0).Admit(t.Context(), ports.QueueEntry{Holder: "a"})
		if err == nil || errors.Is(err, ports.ErrNoBuildSlot) {
			t.Errorf("HOME=%q: err = %v, want a failure, not a deferral", home, err)
		}
	}
}
