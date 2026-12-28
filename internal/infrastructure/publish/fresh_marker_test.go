//go:build unix

package publish

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// What an earlier run left in the box user's caches and Go env file is not
// what a release builds from. A scratch box (its own HOME) holds a marker in
// each cache and a value in Go's user env file; a real process standing in
// for goreleaser, started by the real publish path, reports what it sees.
func TestAReleaseSeesNothingEarlierRunsLeftInTheCaches(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not installed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, v := range []string{"GOPATH", "GOMODCACHE", "GOENV", "CARGO_HOME", "npm_config_cache", "GOFLAGS", "XDG_CONFIG_HOME"} {
		t.Setenv(v, "")
		_ = os.Unsetenv(v)
	}
	for _, dir := range []string{"go/pkg/mod", ".cargo/registry", ".npm/_cacache"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, dir, "KILN-MARKER"), []byte("left by an earlier run\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	goTelemetryOff(t, gobin, append(os.Environ(), "HOME="+home), home)
	w := exec.Command(gobin, "env", "-w", "GOPRIVATE=kiln-marker.invalid")
	w.Env = append(os.Environ(), "HOME="+home)
	if out, err := w.CombinedOutput(); err != nil {
		t.Fatalf("go env -w: %v: %s", err, out)
	}

	report := filepath.Join(t.TempDir(), "seen")
	bin := t.TempDir()
	script := `#!/bin/sh
{
  m=$(go env GOMODCACHE); echo "gomodcache $m"
  [ -f "$m/KILN-MARKER" ] && echo "SEEN go module cache marker"
  c=${CARGO_HOME:-$HOME/.cargo}; [ -f "$c/registry/KILN-MARKER" ] && echo "SEEN cargo marker"
  n=${npm_config_cache:-$HOME/.npm}; [ -f "$n/_cacache/KILN-MARKER" ] && echo "SEEN npm marker"
  echo "goprivate=$(go env GOPRIVATE)"
} > '` + report + `'
mkdir -p dist
printf 'a' > dist/thing_1.4.0_linux_amd64.tar.gz
printf 'x  thing_1.4.0_linux_amd64.tar.gz\n' > dist/checksums.txt
printf '[{"name":"thing_1.4.0_linux_amd64.tar.gz","type":"Archive"},{"name":"checksums.txt","type":"Checksum"}]' > dist/artifacts.json
`
	for name, body := range map[string]string{"goreleaser": script, "cosign": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil { //nolint:gosec // test fixture
			t.Fatal(err)
		}
	}

	repo := gittest.New(t)
	repo.Write(".goreleaser.yaml", signingConfig)
	head := repo.Commit("release config", "main.go", "package main\n")
	repo.Tag("v1.4.0")
	g := NewGoreleaser(execx.NewSystem(), obs.Discard(), "", true)
	g.Binary, g.Cosign, g.FreshDir = filepath.Join(bin, "goreleaser"), filepath.Join(bin, "cosign"), t.TempDir()
	if _, err := g.Publish(t.Context(), ports.PublishRequest{
		RepoDir: repo.Dir, SHA: head, Ref: "refs/tags/v1.4.0", Artifact: binariesArtifact(),
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	seen := string(raw)
	if strings.Contains(seen, "SEEN") || !strings.Contains(seen, "goprivate=\n") ||
		!strings.Contains(seen, "gomodcache "+filepath.Join(g.FreshDir, "kiln-fresh-")) {
		t.Errorf("the release saw what an earlier run left:\n%s", seen)
	}
}

// goTelemetryOff switches Go's telemetry off in home before the test's first
// go command there. Otherwise go starts its telemetry child in that home, and
// the child can still write home's telemetry directory while the test's
// cleanup removes it ("directory not empty"). execx does the same for a
// run's scratch home (goTelemetryOff in confine.go).
func goTelemetryOff(t *testing.T, gobin string, env []string, home string) {
	t.Helper()
	dir := filepath.Join(home, ".config")
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(home, "Library", "Application Support")
	}
	dir = filepath.Join(dir, "go", "telemetry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mode"), []byte("off"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(gobin, "env", "GOTELEMETRY")
	c.Env = env
	out, err := c.Output()
	if err != nil {
		t.Fatalf("go env GOTELEMETRY: %v", err)
	}
	if mode := strings.TrimSpace(string(out)); mode != "off" {
		t.Fatalf("go telemetry is %q in the test's home %s, want off before go runs there", mode, home)
	}
}
