package execx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #339: where the kernel cannot confine a run without secrets (macOS), it
// still gets a scratch HOME, and every tool cache under it, as Linux gives
// one: hygiene, so its tools do not fill the box user's caches by default.
// It is not a boundary, and nothing claims one: KILN_CONFINED stays unset.
func TestWithoutLandlockARunWithoutSecretsGetsAScratchHome(t *testing.T) {
	if LandlockAvailable() {
		t.Skip("this kernel confines: the Landlock tests cover the scratch")
	}
	t.Setenv(confineModeEnv, "auto")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GOPATH", filepath.Join(home, "go"))
	t.Setenv("GOMODCACHE", filepath.Join(home, "go", "pkg", "mod"))
	t.Setenv("CARGO_HOME", filepath.Join(home, ".cargo"))
	t.Setenv("npm_config_cache", filepath.Join(home, ".npm"))
	t.Setenv("NPM_CONFIG_CACHE", filepath.Join(home, ".npm"))
	untrusted := filepath.Join(t.TempDir(), "go-build-untrusted")
	t.Setenv("GOCACHE", untrusted)

	names := []string{"HOME", "TMPDIR", "GOPATH", "GOMODCACHE", "CARGO_HOME", "npm_config_cache", "NPM_CONFIG_CACHE", "GOCACHE", ConfinedEnv}
	script := ""
	for _, n := range names {
		script += `printf '%s=%s\n' ` + n + ` "${` + n + `:-}";`
	}
	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", script},
		Confine: &Confinement{Root: t.TempDir(), Writable: []string{untrusted}},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	seen := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		k, v, _ := strings.Cut(line, "=")
		seen[k] = v
	}

	scratch := seen["HOME"]
	if scratch == "" || contains(home, scratch) || contains(scratch, home) {
		t.Fatalf("HOME = %q: want a scratch apart from the box user's %q", scratch, home)
	}
	if seen["TMPDIR"] != scratch {
		t.Errorf("TMPDIR = %q, want the scratch %q", seen["TMPDIR"], scratch)
	}
	// Each cache is unset, so the tool's default under the scratch HOME
	// applies, or it names a directory in the scratch.
	for _, n := range []string{"GOPATH", "GOMODCACHE", "CARGO_HOME", "npm_config_cache", "NPM_CONFIG_CACHE"} {
		if v := seen[n]; v != "" && !contains(scratch, v) {
			t.Errorf("%s = %q: still the box user's, want it in the scratch %q", n, v, scratch)
		}
	}
	if seen["GOCACHE"] != untrusted {
		t.Errorf("GOCACHE = %q: the untrusted cache kiln granted must stay, %q", seen["GOCACHE"], untrusted)
	}
	if seen[ConfinedEnv] != "" {
		t.Errorf("%s = %q: nothing confined this run, and nothing may say so", ConfinedEnv, seen[ConfinedEnv])
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Errorf("the scratch %s outlived its command: %v", scratch, err)
	}
}

// A run's toolchains stay where the box keeps them: rustup's proxies find
// theirs under RUSTUP_HOME, which defaults to the HOME the scratch replaced.
func TestAScratchHomeKeepsTheBoxsRustToolchains(t *testing.T) {
	if LandlockAvailable() {
		t.Skip("this kernel confines: the Landlock tests cover the scratch")
	}
	t.Setenv(confineModeEnv, "auto")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, ".rustup"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUSTUP_HOME", "")
	if err := os.Unsetenv("RUSTUP_HOME"); err != nil {
		t.Fatal(err)
	}
	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", `printf %s "${RUSTUP_HOME:-}"`},
		Confine: &Confinement{Root: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Stdout != filepath.Join(home, ".rustup") {
		t.Errorf("RUSTUP_HOME = %q, want the box's toolchains %q", res.Stdout, filepath.Join(home, ".rustup"))
	}
}

// A command that asked for confinement and did not get it, as the operator
// chose, runs with the environment it would have had: an inherited one stays
// inherited, not emptied down to kiln's own hardening.
func TestConfineOffKeepsTheInheritedEnvironment(t *testing.T) {
	t.Setenv(confineModeEnv, "off")
	t.Setenv("KILN_TEST_INHERITED", "kept")
	res, err := NewSystem().Run(t.Context(), Cmd{
		Name: "sh", Args: []string{"-c", `printf %s "${KILN_TEST_INHERITED:-gone}"`},
		Confine: &Confinement{Root: t.TempDir()},
	})
	if err != nil || res.Stdout != "kept" {
		t.Fatalf("Run = %q, %v; want the inherited environment", res.Stdout, err)
	}
}
