//go:build unix

package execx

import (
	"errors"
	"strings"
	"testing"
)

// A command ended by a signal kiln did not send (the out-of-memory killer,
// jetsam, an operator's kill) says so (#332): Go reports exit -1, which
// alone reads like any other failure.
func TestACommandKilledByASignalSaysWhichSignal(t *testing.T) {
	_, err := NewSystem().Run(t.Context(), Cmd{Name: "sh", Args: []string{"-c", "kill -9 $$"}})
	var ee *ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want an ExitError", err)
	}
	if ee.Signal != 9 || ee.Code != -1 {
		t.Errorf("signal %d, code %d; want signal 9, code -1", ee.Signal, ee.Code)
	}
	if sig, ok := KilledBy(err); !ok || sig != 9 {
		t.Errorf("KilledBy = %d, %v; want 9, true", sig, ok)
	}
	if got := ee.Summary(); !strings.Contains(got, "killed by signal 9 (killed)") {
		t.Errorf("summary %q does not name the signal", got)
	}

	// An ordinary non-zero exit names no signal.
	_, err = NewSystem().Run(t.Context(), Cmd{Name: "sh", Args: []string{"-c", "exit 3"}})
	if _, ok := KilledBy(err); ok {
		t.Errorf("exit 3 read as a signal: %v", err)
	}
	if code, _ := ExitCode(err); code != 3 {
		t.Errorf("exit code %d, want 3", code)
	}
}
