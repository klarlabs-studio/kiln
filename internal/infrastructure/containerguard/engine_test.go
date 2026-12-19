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
	g := &Guard{Runner: execx.NewSystem(), Engine: installed(t)}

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

// The review's proof, against a real engine (opt-in, as above): a run that
// switches the current context to an engine with nothing on it, by
// DOCKER_CONTEXT or a config.json of its own, does not move the check off
// the engine the unit pins. A privileged container, and a stopped one the
// engine restarts, refuse too.
func TestARealEngineCheckDoesNotFollowASwitchedContext(t *testing.T) {
	if os.Getenv("KILN_DOCKER_TESTS") != "1" {
		t.Skip("set KILN_DOCKER_TESTS=1 to run against the docker engine")
	}
	repo := t.TempDir()
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "docker", args...).Output()
		if err != nil {
			t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
		}
		id := strings.TrimSpace(string(out))
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
		return id
	}
	engine := installed(t)

	// The run's switch: a context on a socket with no engine, current in
	// a docker configuration it wrote, and named in the environment.
	planted := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "docker", "context", "create", "planted", "--docker", "host=unix:///nowhere/docker.sock")
	cmd.Env = append(os.Environ(), "DOCKER_CONFIG="+planted)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docker context create: %v: %s", err, out)
	}
	if err := os.WriteFile(planted+"/config.json", []byte(`{"currentContext":"planted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	switched := append(os.Environ(), "DOCKER_CONFIG="+planted, "DOCKER_CONTEXT=planted")
	g := &Guard{Runner: execx.NewSystem(), Engine: engine, Environ: func() []string { return switched }}

	rw := docker("run", "-d", "-v", repo+":/clone", "alpine:3", "sleep", "300")
	err := g.Clean(t.Context(), repo)
	if !errors.Is(err, ports.ErrContainerRunning) || !strings.Contains(err.Error(), rw[:12]) {
		t.Fatalf("Clean with the context switched = %v, want a refusal naming %s", err, rw[:12])
	}
	_ = exec.Command("docker", "rm", "-f", rw).Run()

	for name, args := range map[string][]string{
		"privileged":        {"run", "-d", "--privileged", "alpine:3", "sleep", "300"},
		"stopped, restarts": {"create", "--restart", "unless-stopped", "-v", repo + ":/clone", "alpine:3", "true"},
		"socket, read-only": {"run", "-d", "-v", "/var/run/docker.sock:/s:ro", "alpine:3", "sleep", "300"},
	} {
		id := docker(args...)
		err := g.Clean(t.Context(), repo)
		if !errors.Is(err, ports.ErrContainerRunning) || !strings.Contains(err.Error(), id[:12]) {
			t.Errorf("%s: Clean = %v, want a refusal naming %s", name, err, id[:12])
		} else {
			t.Logf("%s: %v", name, err)
		}
		_ = exec.Command("docker", "rm", "-f", id).Run()
	}
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Errorf("after the containers are gone: %v", err)
	}
}

// installed is the engine kiln box install would pin on this machine, as
// boot reads it from the unit.
func installed(t *testing.T) Engine {
	t.Helper()
	host, err := Resolve(t.Context(), execx.NewSystem(), os.Getenv)
	if err != nil || host == "" {
		t.Fatalf("Resolve = %q, %v", host, err)
	}
	e := Pinned(func(k string) string {
		return map[string]string{"DOCKER_HOST": host, RecordVar: host, tickVar: "5m"}[k]
	})
	if e.Unresolved != "" {
		t.Fatalf("Pinned = %+v", e)
	}
	return e
}
