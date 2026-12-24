//go:build unix

package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// The user's run lock is one kernel lock in the user's home: a second run
// of the user is told it is busy, as a full machine is (ErrNoBuildSlot), and
// who holds it; once the first gives it back the next takes it.
func TestTheUserRunLockAdmitsOneRunAndNamesTheHolder(t *testing.T) {
	home := t.TempDir()
	u := NewUserRunLock(UserRunLockPath(home))
	if got, want := UserRunLockPath(home), filepath.Join(home, ".kiln", "user.lock"); got != want {
		t.Errorf("path %s, want %s", got, want)
	}

	first, err := u.TryAcquire("kiln watch /boxes/vorhut vorhut")
	if err != nil {
		t.Fatal(err)
	}
	_, err = u.TryAcquire("kiln watch /boxes/senat-os senat-os")
	if !errors.Is(err, ports.ErrNoBuildSlot) || !errors.Is(err, ports.ErrUserBusy) {
		t.Fatalf("second run: err = %v, want ErrNoBuildSlot and ErrUserBusy", err)
	}
	if want := fmt.Sprintf("pid %d (kiln watch /boxes/vorhut vorhut)", os.Getpid()); !strings.Contains(err.Error(), want) {
		t.Errorf("second run: err = %v, want it to name %q", err, want)
	}

	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	next, err := u.TryAcquire("kiln watch /boxes/senat-os senat-os")
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	_ = next.Release()
	info, err := os.Stat(UserRunLockPath(home))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("lock file mode %v, want 0600: only the user", info.Mode().Perm())
	}
}

// A lock that cannot be taken at all is an error, not a busy user: the run
// fails loudly instead of building without the lock or waiting forever.
func TestAUserRunLockThatCannotBeTakenIsAnError(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".kiln"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewUserRunLock(UserRunLockPath(home)).TryAcquire("kiln watch")
	if err == nil || errors.Is(err, ports.ErrUserBusy) || errors.Is(err, ports.ErrNoBuildSlot) {
		t.Fatalf("err = %v, want a plain error", err)
	}
}
