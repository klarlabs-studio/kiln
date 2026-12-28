package freshcache

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func valueOf(env []string, name string) (string, int) {
	v, n := "", 0
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, name) {
			v, n = val, n+1
		}
	}
	return v, n
}

// A set's environment replaces what the run inherited, never adds a second
// value beside it: a tool reading the first match would keep the old one.
func TestTheEnvironmentReplacesTheInheritedCaches(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	env := s.Env([]string{
		"PATH=/usr/bin", "GOMODCACHE=/old/mod", "GOCACHE=/old/build", "CARGO_HOME=/old/cargo",
		"GOENV=/old/env", "npm_config_cache=/old/npm", "NPM_CONFIG_USERCONFIG=/old/npmrc",
		"npm_config_globalconfig=/old/global",
	})
	for name, want := range map[string]string{
		"GOMODCACHE": filepath.Join(s.Root, "go-mod"), "GOCACHE": filepath.Join(s.Root, "go-build"),
		"CARGO_HOME": filepath.Join(s.Root, "cargo"), "GOENV": "off",
		"npm_config_cache":        filepath.Join(s.Root, "npm"),
		"npm_config_userconfig":   filepath.Join(s.Root, "npmrc"),
		"npm_config_globalconfig": filepath.Join(s.Root, "npmrc-global"),
	} {
		if got, n := valueOf(env, name); got != want || n != 1 {
			t.Errorf("%s = %q (%d values), want only %q", name, got, n, want)
		}
	}
	if got, _ := valueOf(env, "PATH"); got != "/usr/bin" {
		t.Errorf("PATH = %q, want it kept", got)
	}
}

// Every set is new, empty and the box user's alone.
func TestEverySetIsNewAndPrivate(t *testing.T) {
	parent := t.TempDir()
	a, err := New(parent)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(parent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	if a.Root == b.Root {
		t.Fatalf("two sets share %s", a.Root)
	}
	for _, dir := range []string{a.Root, filepath.Join(a.Root, "go-mod"), filepath.Join(a.Root, "cargo")} {
		fi, err := os.Stat(dir)
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, mode %v; want a 0700 directory", dir, err, fi.Mode().Perm())
		}
	}
	for _, f := range []string{"npmrc", "npmrc-global"} {
		raw, err := os.ReadFile(filepath.Join(a.Root, f))
		if err != nil || len(raw) != 0 {
			t.Errorf("%s: %v, %q; want an empty file", f, err, raw)
		}
	}
}

// Go, given a set's environment, uses its caches and reads no user env file:
// a value written there is not seen.
func TestGoUsesTheSetAndNoUserEnvFile(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not installed")
	}
	home := t.TempDir()
	base := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "GOTOOLCHAIN=local"}
	goTelemetryOff(t, gobin, base, home)
	w := exec.Command(gobin, "env", "-w", "GOPRIVATE=kiln-marker.invalid")
	w.Env = base
	if out, err := w.CombinedOutput(); err != nil {
		t.Fatalf("go env -w: %v: %s", err, out)
	}

	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r := exec.Command(gobin, "env", "GOMODCACHE", "GOCACHE", "GOPRIVATE")
	r.Env = s.Env(base)
	out, err := r.Output()
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") // an empty value is an empty line
	if len(lines) != 3 || lines[0] != filepath.Join(s.Root, "go-mod") || lines[1] != filepath.Join(s.Root, "go-build") || lines[2] != "" {
		t.Errorf("go env = %q, want the set's caches and no GOPRIVATE from the user's env file", lines)
	}
}

// npm, given a set's environment, reads neither the user's nor the global
// npmrc.
func TestNpmReadsNoUserOrGlobalConfig(t *testing.T) {
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("npm is not installed")
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".npmrc"), []byte("fund=false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	c := exec.Command(npm, "config", "get", "fund", "cache")
	c.Env = s.Env([]string{"HOME=" + home, "PATH=" + os.Getenv("PATH")})
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(out))
	if len(got) != 2 || got[0] != "fund=true" && got[0] != "true" || !strings.HasSuffix(string(out), filepath.Join(s.Root, "npm")+"\n") {
		t.Errorf("npm config = %q, want fund at its default (the user's npmrc unread) and the set's cache", out)
	}
}

// Close removes the set, Go's read-only module files included.
func TestCloseRemovesEvenReadOnlyModules(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(s.Root, "go-mod", "example.com", "m@v1.0.0")
	if err := os.MkdirAll(mod, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mod, "m.go"), []byte("package m\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(mod, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Root); !os.IsNotExist(err) {
		t.Errorf("%s still there: %v", s.Root, err)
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
