//go:build unix

package execx

import (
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
	if small.PeakRSS <= 0 || small.PeakRSS >= 32*mib {
		t.Errorf("a bare shell's peak %d bytes, want a few MiB, in bytes", small.PeakRSS)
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
