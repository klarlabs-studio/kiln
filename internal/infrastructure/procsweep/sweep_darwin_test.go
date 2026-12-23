package procsweep

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// escape is a gate step that leaves its process group the way #237
// describes: it forks, the child calls setsid() and forks again, and the
// grandchild writes a file once the test creates the go file, which the
// test does only after the sweep: a sweep slower than any fixed sleep then
// never looks like a write after it. Without the go file within a minute
// the grandchild leaves without writing. The nonce in its argv is what the
// test's sweep is scoped to.
// The step itself waits half a second before it returns, so the child has
// left the group by the time kiln kills it: the escape is the fixture, not a
// race with the group kill. The grandchild closes its stdio as a daemon
// does; holding the step's pipes would keep the step from returning.
const escape = `use POSIX; if (fork) { select(undef, undef, undef, 0.5); exit 0 } POSIX::setsid(); exit 0 if fork; close STDIN; close STDOUT; close STDERR; for (1..1200) { last if -e $ARGV[1]; select(undef, undef, undef, 0.05) } exit 0 unless -e $ARGV[1]; open(F, ">", $ARGV[0]) or die; print F "planted"; close F`

// runEscapee runs the step; the leftover writes out once goFile exists.
func runEscapee(t *testing.T, out, goFile, nonce string) {
	t.Helper()
	_, err := execx.NewSystem().Run(t.Context(), execx.Cmd{Name: "perl", Args: []string{"-e", escape, out, goFile, nonce}})
	if err != nil {
		t.Fatalf("the step: %v", err)
	}
}

// letGo tells the leftover to write now, if it still lives.
func letGo(t *testing.T, goFile string) {
	t.Helper()
	if err := os.WriteFile(goFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// argvNames scopes a sweep to the processes whose argv carries nonce, so a
// sweep on a developer's machine stops nothing else.
func argvNames(nonce string) func(Proc) bool {
	return func(p Proc) bool {
		raw, err := unix.SysctlRaw("kern.procargs2", p.PID)
		return err == nil && bytes.Contains(raw, []byte(nonce))
	}
}

// #237, on real processes: the step returned and its group was killed, but
// its setsid grandchild survives and writes afterwards. The sweep stops it
// before it can.
func TestALeftoverThatLeftItsGroupIsStoppedBeforeItWrites(t *testing.T) {
	t.Run("without a sweep the leftover writes after the run", func(t *testing.T) {
		dir := t.TempDir()
		out, goFile := filepath.Join(dir, "planted"), filepath.Join(dir, "go")
		nonce := fmt.Sprintf("kiln-237-control-%d", time.Now().UnixNano())
		runEscapee(t, out, goFile, nonce)
		t.Cleanup(func() { sweepNow(t, nonce) })
		letGo(t, goFile)
		if waitFor(out, 10*time.Second) != nil {
			t.Fatal("fixture: the leftover never wrote, so this test proves nothing")
		}
	})
	t.Run("the sweep stops it first", func(t *testing.T) {
		dir := t.TempDir()
		out, goFile := filepath.Join(dir, "planted"), filepath.Join(dir, "go")
		nonce := fmt.Sprintf("kiln-237-sweep-%d", time.Now().UnixNano())
		s := New(t.TempDir())
		s.Scope = argvNames(nonce)
		s.scheduled = nil // the developer's own crontab and launchd jobs are not the test's
		sweep, err := s.Begin(t.Context(), "/box/repo")
		if err != nil {
			t.Fatal(err)
		}
		runEscapee(t, out, goFile, nonce)
		t.Cleanup(func() { sweepNow(t, nonce) })
		if err := sweep.Finish(t.Context()); err != nil {
			t.Fatalf("Finish: %v", err)
		}
		// Only now may a leftover the sweep missed write; one it stopped
		// never sees the go file.
		letGo(t, goFile)
		if waitFor(out, 4*time.Second) == nil {
			t.Fatal("the leftover wrote after the sweep")
		}
	})
}

func waitFor(path string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return os.ErrNotExist
}

// sweepNow stops a test's leftovers whatever the test concluded.
func sweepNow(t *testing.T, nonce string) {
	s := New(t.TempDir())
	s.Scope = argvNames(nonce)
	s.scheduled = nil // the developer's own crontab and launchd jobs are not the test's
	if sweep, err := s.Begin(t.Context(), "/cleanup"); err == nil {
		s.now = func() time.Time { return time.Now().Add(-time.Hour) }
		_ = sweep.Finish(t.Context())
	}
}

// The real boot time is read, and is before this test started.
func TestTheBootTimeIsReadFromTheKernel(t *testing.T) {
	booted, err := bootTime()
	if err != nil {
		t.Fatal(err)
	}
	if booted.IsZero() || !booted.Before(time.Now()) {
		t.Errorf("boot time %v", booted)
	}
	if New(t.TempDir()).boot == nil {
		t.Error("a box's sweeper does not know when the machine booted")
	}
}
