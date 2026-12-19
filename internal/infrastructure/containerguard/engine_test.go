package containerguard

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// Against a real engine, opt-in (KILN_DOCKER_TESTS=1, with alpine:3 present):
// a detached container mounting the clone writable refuses a trusted start
// until it is removed; mounted read-only, it does not.
func TestARealDetachedContainerOnTheCloneRefusesATrustedStart(t *testing.T) {
	if os.Getenv("KILN_DOCKER_TESTS") != "1" {
		t.Skip("set KILN_DOCKER_TESTS=1 to run against the docker engine")
	}
	repo := t.TempDir()
	start := func(mode string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "docker", "run", "-d", "--rm",
			"-v", repo+":/clone"+mode, "alpine:3", "sleep", "300").Output()
		if err != nil {
			t.Fatalf("docker run: %v", err)
		}
		id := strings.TrimSpace(string(out))
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
		return id
	}
	g := &Guard{Runner: execx.NewSystem()}

	ro := start(":ro")
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Errorf("a read-only mount refused the start: %v", err)
	}
	_ = exec.Command("docker", "rm", "-f", ro).Run()

	rw := start("")
	err := g.Clean(t.Context(), repo)
	if !errors.Is(err, ports.ErrContainerRunning) || !strings.Contains(err.Error(), rw[:12]) {
		t.Fatalf("Clean beside a writable mount of the clone = %v, want a refusal naming %s", err, rw[:12])
	}
	t.Log(err)
	if err := exec.Command("docker", "rm", "-f", rw).Run(); err != nil {
		t.Fatal(err)
	}
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Errorf("after the container is gone: %v", err)
	}
}
