//go:build unix

package execx

import (
	"syscall"
	"testing"
)

// The peak resident memory of a command's largest process, from the
// kernel's accounting of the wait (#192): a descendant the command waited
// for counts, the figure is in bytes on every platform, and a failing
// command reports it too (a failing gate's figure is kept).
func TestACommandReportsThePeakMemoryOfItsLargestProcess(t *testing.T) {
	const mib = 1 << 20
	small, err := NewSystem().Run(t.Context(), Cmd{Name: "sh", Args: []string{"-c", "true"}})
	if err != nil {
		t.Fatal(err)
	}
	// On Linux a child's figure starts at the peak of the process that
	// started it (the address space it shared until exec), so a bare
	// shell reports at most the test binary's own peak: with -race over
	// 32 MiB. macOS has no such floor.
	var self syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &self); err != nil {
		t.Fatal(err)
	}
	limit := max(widen(self.Maxrss)*maxrssUnit, 32*mib)
	if small.PeakRSS <= 0 || small.PeakRSS > limit {
		t.Errorf("a bare shell's peak %d bytes, want at most the larger of a few MiB and the test's own peak (%d bytes), in bytes",
			small.PeakRSS, limit)
	}

	// A nested shell's awk holds one 32 MiB line; the outer shell only
	// waits, then fails.
	hold := `sh -c 'head -c 33554432 /dev/zero | tr "\0" a | awk "{ n = length(\$0) } END { print n }"'`
	held, err := NewSystem().Run(t.Context(), Cmd{Name: "sh", Args: []string{"-c", hold + "; exit 3"}})
	if code, _ := ExitCode(err); code != 3 {
		t.Fatalf("exit %d (%v), want 3", code, err)
	}
	if held.PeakRSS < 32*mib || held.PeakRSS > 4096*mib {
		t.Errorf("peak %d bytes (%d MiB), want at least the 32 MiB a descendant held, in bytes", held.PeakRSS, held.PeakRSS/mib)
	}
}
