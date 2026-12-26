package execx

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A run without secrets gets a scratch HOME. In a HOME of its own the first
// go command starts its telemetry child in a session of its own, which
// writes into HOME after go exited: the scratch came back after kiln removed
// it, a folder left behind for every such run. The scratch starts with Go's
// telemetry off, so go starts no child.
func TestAScratchHomeIsGoneForGoodAfterTheRun(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed")
	}
	t.Setenv(confineModeEnv, "auto")
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("HOME", t.TempDir())

	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", `go env GOTELEMETRY && printf 'HOME=%s\n' "$HOME"`},
		Confine: &Confinement{Root: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, res.Stderr)
	}
	mode, scratch, _ := strings.Cut(strings.TrimSpace(res.Stdout), "\nHOME=")
	if mode != "off" {
		t.Errorf("go's telemetry in the scratch HOME is %q, want off", mode)
	}
	if scratch == "" {
		t.Fatalf("no HOME in %q", res.Stdout)
	}
	// The child wrote within milliseconds of go's exit; give it seconds.
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if _, err := os.Stat(scratch); err == nil {
			t.Fatalf("the scratch HOME %s is there again after the run", scratch)
		}
	}
}
