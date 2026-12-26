package prove

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// The caches a gate's tools read, as each tool finds them: its variable,
// else its default under HOME. A shell function, so the planting gate and
// the reading one resolve them the same way.
const cacheDirs = `dirs() {
  echo "${GOMODCACHE:-${GOPATH:-$HOME/go}/pkg/mod}"
  echo "${CARGO_HOME:-$HOME/.cargo}/registry/src"
  echo "${npm_config_cache:-$HOME/.npm}/_cacache"
  [ -n "${GOCACHE:-}" ] && echo "$GOCACHE"
  return 0
}
`

// gateScript is a stand-in warden: on `run pre-push` it runs body, and to
// anything else (a question about its flags) it answers nothing.
func gateScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "warden")
	script := "#!/bin/sh\ncase \"$*\" in *pre-push*) ;; *) exit 0;; esac\n" + cacheDirs + body
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // a test's own script
		t.Fatal(err)
	}
	return path
}

// boxHome stands in for the box user's home: HOME points at it, and no cache
// variable is set, so every tool's cache is its default there.
func boxHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{"GOPATH", "GOMODCACHE", "GOCACHE", "CARGO_HOME", "npm_config_cache", "GOENV"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// #339 (B2-T9): on macOS a run without secrets is not confined, so it can
// write the module, Cargo and npm caches a run with secrets reads, through
// its environment or by absolute path. A run with secrets, which may
// publish, builds with caches no earlier run wrote: it sees none of the
// markers an untrusted gate planted, wherever it planted them.
func TestAGateWithSecretsSeesNothingAnUntrustedGateWrote(t *testing.T) {
	home := boxHome(t)
	trustedGoCache := filepath.Join(t.TempDir(), "gocache")
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")

	// The untrusted gate plants a marker in every cache its environment
	// names, and in the box's own by absolute path, as it can on macOS.
	boxDirs := []string{
		filepath.Join(home, "go", "pkg", "mod"),
		filepath.Join(home, ".cargo", "registry", "src"),
		filepath.Join(home, ".npm", "_cacache"),
		trustedGoCache,
	}
	plant := "for d in $(dirs)"
	for _, d := range boxDirs {
		plant += " '" + d + "'"
	}
	plant += "; do mkdir -p \"$d\" 2>/dev/null && : > \"$d/KILN-DEMO-MARKER\" 2>/dev/null; done; exit 0\n"
	untrusted := NewWarden(execx.NewSystem(), gateScript(t, plant), "nox")
	untrusted.GoCache = trustedGoCache
	if err := untrusted.Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: isolation.For(isolation.EventPullRequest, true),
	}); err != nil {
		t.Fatalf("untrusted gate: %v", err)
	}
	if runtime.GOOS == "darwin" {
		// The demonstration's premise: unconfined, it reached the box's caches.
		if _, err := os.Stat(filepath.Join(home, "go", "pkg", "mod", "KILN-DEMO-MARKER")); err != nil {
			t.Fatalf("the untrusted gate could not plant its marker, so this test shows nothing: %v", err)
		}
	}

	for _, event := range []isolation.Event{isolation.EventPush, isolation.EventTag} {
		look := "for d in $(dirs); do [ -e \"$d/KILN-DEMO-MARKER\" ] && echo \"SEES $d\"; done; exit 0\n"
		trusted := NewWarden(execx.NewSystem(), gateScript(t, look), "nox")
		trusted.GoCache = trustedGoCache
		var out bytes.Buffer
		if err := trusted.Prove(t.Context(), ports.ProveRequest{
			RepoDir: repo.Dir, SHA: sha, Policy: isolation.For(event, false), Output: &out,
		}); err != nil {
			t.Fatalf("%s gate: %v", event, err)
		}
		for _, line := range strings.Split(out.String(), "\n") {
			if !strings.HasPrefix(line, "SEES ") {
				continue
			}
			// On Linux a release keeps the trusted Go build cache, which
			// Landlock keeps runs without secrets from writing (ADR 0019).
			if runtime.GOOS != "darwin" && strings.TrimPrefix(line, "SEES ") == trustedGoCache {
				continue
			}
			t.Errorf("a %s gate %s", event, strings.ToLower(line[:4])+line[4:]+": a marker an untrusted gate wrote")
		}
	}
}

// The gate's own caches are gone when it ends, whether it passed, failed or
// was cancelled (#339): on a box short of disk, a release leaves nothing.
func TestAGatesOwnCachesAreRemovedHoweverItEnds(t *testing.T) {
	boxHome(t)
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")
	for name, c := range map[string]struct {
		body   string
		cancel bool
	}{
		"passed": {body: "exit 0\n"},
		"failed": {body: "exit 1\n"},
		// The gate fills its cache, then hangs until it is cancelled.
		"cancelled": {body: ": > \"$GOMODCACHE/half\"; : > \"$(dirname \"$GOMODCACHE\")/started\"; sleep 30\n", cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			fresh := t.TempDir()
			w := NewWarden(execx.NewSystem(), gateScript(t, "[ -d \"$GOMODCACHE\" ] || exit 3\n"+c.body), "nox")
			w.FreshDir = fresh
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if c.cancel {
				go func() {
					for ctx.Err() == nil {
						if m, _ := filepath.Glob(filepath.Join(fresh, "*", "started")); len(m) > 0 {
							cancel()
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			err := w.Prove(ctx, ports.ProveRequest{RepoDir: repo.Dir, SHA: sha, Policy: trusted})
			if name == "passed" && err != nil {
				t.Fatalf("Prove: %v", err)
			}
			if name != "passed" && err == nil {
				t.Fatal("Prove passed")
			}
			if left, _ := os.ReadDir(fresh); len(left) > 0 {
				t.Errorf("a %s gate left %d set(s) of caches behind, %s first", name, len(left), left[0].Name())
			}
		})
	}
}

// A gate that cannot have caches of its own does not run on the box's: it
// fails before its first command, as the machine's fault, not the commit's.
func TestAGateThatCannotHaveItsOwnCachesDoesNotRun(t *testing.T) {
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	w := NewWarden(execx.NewSystem(), gateScript(t, ": > '"+ran+"'\n"), "nox")
	w.FreshDir = notADir
	err := w.Prove(t.Context(), ports.ProveRequest{RepoDir: repo.Dir, SHA: sha, Policy: trusted, Setup: ": > '" + ran + "'"})
	if err == nil {
		t.Fatal("Prove passed without caches of its own")
	}
	if errors.Is(err, ports.ErrGateFailed) {
		t.Errorf("err = %v: the commit is not at fault for the machine's caches", err)
	}
	if _, serr := os.Stat(ran); serr == nil {
		t.Error("the setup or the gate ran without caches of its own")
	}
}

// A gate without secrets makes no set: its scratch home is its cache.
func TestAnUntrustedGateMakesNoSetOfCaches(t *testing.T) {
	boxHome(t)
	repo := gittest.New(t)
	sha := repo.Commit("first", "a.txt", "x\n")
	fresh := t.TempDir()
	var out bytes.Buffer
	w := NewWarden(execx.NewSystem(), gateScript(t, "echo \"MOD ${GOMODCACHE:-unset}\"\n"), "nox")
	w.FreshDir = fresh
	if err := w.Prove(t.Context(), ports.ProveRequest{
		RepoDir: repo.Dir, SHA: sha, Policy: isolation.For(isolation.EventPullRequest, false), Output: &out,
	}); err != nil {
		t.Fatalf("Prove: %v", err)
	}
	if strings.Contains(out.String(), fresh) {
		t.Errorf("an untrusted gate was given a set of caches: %s", out.String())
	}
}

// The runner identity of a gate with fresh caches is the same from run to
// run (it names the caches as the run's own, not by their directory), and
// not the identity of a gate that reads the box's caches.
func TestTheRunnerIdentityNamesTheRunsOwnCaches(t *testing.T) {
	w := NewWarden(execx.NewSystem(), "warden", "nox")
	push := isolation.For(isolation.EventPush, false)
	first, second := w.RunnerEnviron(push), w.RunnerEnviron(push)
	if !slices.Equal(first, second) {
		t.Fatalf("two runs of one box differ: %q / %q", first, second)
	}
	if got := envValue(first, "GOMODCACHE"); !strings.HasPrefix(got, freshRunCaches) {
		t.Errorf("GOMODCACHE = %q: want the run's own caches named as such", got)
	}
	if got := envValue(first, "GOENV"); got != "off" {
		t.Errorf("GOENV = %q: the gate runs without the user's go env file", got)
	}
}

// envValue is name's value in env, the last one as a process reads it.
func envValue(env []string, name string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], name+"="); ok {
			return v
		}
	}
	return ""
}
