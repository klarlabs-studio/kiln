package freshcache

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A nil environment means "the process's own" to execx. Env must keep that
// meaning: a set's variables on top of what the run inherits, never instead
// of it (PATH, HOME, DOCKER_HOST, DOCKER_CONFIG and the registry login).
func TestTheEnvironmentOfNilIsTheInheritedOneWithTheSet(t *testing.T) {
	t.Setenv("KILN_TEST_INHERITED", "marker")
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	env := s.Env(nil)
	for _, want := range []string{"PATH=" + os.Getenv("PATH"), "KILN_TEST_INHERITED=marker", "GOENV=off"} {
		if !slices.Contains(env, want) {
			t.Errorf("Env(nil) lacks %q", want)
		}
	}
}

// What the user's tool configuration no longer gives a release comes from
// the box's environment, which passes through untouched: Go's module
// settings, Cargo's registries and tokens, npm's registry and tokens.
func TestPrivateRegistrySettingsFromTheEnvironmentPassThrough(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	in := []string{
		"GOPRIVATE=git.example.invalid/*", "GOPROXY=https://proxy.example.invalid", "GONOSUMDB=git.example.invalid",
		"GONOSUMCHECK=1", "GOAUTH=netrc", "GOFLAGS=-mod=readonly",
		"CARGO_REGISTRIES_ACME_INDEX=sparse+https://cargo.example.invalid/", "CARGO_REGISTRIES_ACME_TOKEN=t1",
		"CARGO_REGISTRY_TOKEN=t2", "CARGO_NET_GIT_FETCH_WITH_CLI=true",
		"NPM_TOKEN=t3", "npm_config_registry=https://npm.example.invalid/", "NODE_AUTH_TOKEN=t4",
	}
	env := s.Env(in)
	for _, kv := range in {
		if !slices.Contains(env, kv) {
			t.Errorf("%s did not pass through", kv)
		}
	}
}

// Go honours its module settings from the environment with GOENV=off.
func TestGoReadsModuleSettingsFromTheEnvironment(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not installed")
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	home := t.TempDir()
	env := s.Env([]string{"HOME=" + home, "XDG_CONFIG_HOME=", "PATH=" + os.Getenv("PATH"), "GOTOOLCHAIN=local",
		"GOPRIVATE=git.example.invalid/*", "GOPROXY=https://proxy.example.invalid"})
	// In a HOME of its own the first go command starts its telemetry child
	// in a session of its own, which writes into HOME/.config/go/telemetry
	// after go exited: TempDir's cleanup failed on it, or the child wrote
	// the directory again after the cleanup. Off in this HOME, go starts none.
	off := exec.Command(gobin, "telemetry", "off")
	off.Env = env
	if out, err := off.CombinedOutput(); err != nil {
		t.Fatalf("go telemetry off: %v\n%s", err, out)
	}
	c := exec.Command(gobin, "env", "GOPRIVATE", "GOPROXY")
	c.Env = env
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != "git.example.invalid/*\nhttps://proxy.example.invalid\n" {
		t.Errorf("go env = %q", got)
	}
	// Go's config dir is HOME/.config on Linux, HOME/Library/Application
	// Support on macOS: look for its telemetry anywhere in HOME.
	_ = filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && strings.HasSuffix(path, filepath.Join("go", "telemetry", "local")) {
			t.Errorf("go kept telemetry in the test's HOME (%s): its child may write there after the test", path)
		}
		return nil
	})
}

// npm, with the user's and global npmrc empty, still reads a registry from
// the environment, and the project's own .npmrc, whose ${VAR} references it
// expands from the environment: that is where a token goes.
func TestNpmReadsTheEnvironmentAndTheProjectsNpmrc(t *testing.T) {
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("npm is not installed")
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "package.json"), []byte(`{"name":"p","version":"1.0.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".npmrc"), []byte("@acme:registry=${KILN_TEST_SCOPE_REGISTRY}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(npm, "config", "get", "registry", "@acme:registry")
	c.Dir = project
	c.Env = s.Env([]string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH"),
		"npm_config_registry=https://npm.example.invalid/", "KILN_TEST_SCOPE_REGISTRY=https://scope.example.invalid/"})
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(out))
	want := []string{"registry=https://npm.example.invalid/", "@acme:registry=https://scope.example.invalid/"}
	if !slices.Equal(got, want) && !slices.Equal(got, []string{"https://npm.example.invalid/", "https://scope.example.invalid/"}) {
		t.Errorf("npm config = %q, want %q", got, want)
	}
}

// A link a build step left in the set is removed itself: what it points to
// is never followed, never made writable and never removed.
func TestRemovingASetNeverFollowsOrChmodsALink(t *testing.T) {
	outside := t.TempDir()
	keepDir := filepath.Join(outside, "dir")
	keepFile := filepath.Join(outside, "file")
	if err := os.Mkdir(keepDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keepDir, "inner"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepFile, []byte("y"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keepDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(keepDir, 0o700) })

	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ro := filepath.Join(s.Root, "go-mod", "m@v1")
	if err := os.MkdirAll(ro, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"to-dir": keepDir, "to-file": keepFile} {
		if err := os.Symlink(target, filepath.Join(ro, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Lstat(s.Root); !os.IsNotExist(err) {
		t.Errorf("the set is still there: %v", err)
	}
	for path, mode := range map[string]os.FileMode{keepDir: 0o555, keepFile: 0o444} {
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode().Perm() != mode {
			t.Errorf("%s: %v, mode %v; want it untouched at %v", path, err, fi.Mode().Perm(), mode)
		}
	}
	if _, err := os.Stat(filepath.Join(keepDir, "inner")); err != nil {
		t.Errorf("a file behind the link went: %v", err)
	}
}

// A set whose root is a link (swapped in after it was made) is the link
// alone: RemoveTree removes it and leaves its target.
func TestRemoveTreeOfALinkRemovesOnlyTheLink(t *testing.T) {
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), Prefix+"swapped")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := RemoveTree(link); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("the link is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "keep")); err != nil {
		t.Errorf("the link's target lost its file: %v", err)
	}
}
