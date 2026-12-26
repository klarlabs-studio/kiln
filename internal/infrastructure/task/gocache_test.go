package task_test

import (
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/freshcache"
	"go.klarlabs.de/kiln/internal/infrastructure/task"
)

func runWithCache(t *testing.T, cache string, policy isolation.Policy) string {
	t.Helper()
	var out strings.Builder
	r := task.New(execx.NewSystem())
	r.GoCache = cache
	res := r.Run(t.Context(), ports.TaskRequest{
		Name: "check", Task: config.Task{Run: `echo "gocache=[${GOCACHE:-unset}] token=[${GITHUB_TOKEN:-absent}]"`},
		Dir: t.TempDir(), Policy: policy, Output: &out,
	})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	return out.String()
}

// A task that runs `go build` is as much a cache writer as the gate. On
// macOS a task with secrets builds with a Go build cache of its own (#339).
func TestATaskUsesKilnsGoCache(t *testing.T) {
	t.Setenv("GOCACHE", "")
	out := runWithCache(t, "/cache/kiln/go-build", trusted)
	if freshcache.GoBuildFresh {
		if !strings.Contains(out, freshcache.Prefix) {
			t.Errorf("output = %q, want the task's own GOCACHE on this platform", strings.TrimSpace(out))
		}
		return
	}
	if !strings.Contains(out, "gocache=[/cache/kiln/go-build]") {
		t.Errorf("output = %q, want kiln's GOCACHE", strings.TrimSpace(out))
	}
}

func TestAForkTaskUsesKilnsGoCacheAndStillCannotReadSecrets(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "super-secret-value")
	// A real directory: on Linux the fork task runs confined, and kiln
	// creates the untrusted cache before granting it.
	cache := filepath.Join(t.TempDir(), "kiln", "go-build")
	out := runWithCache(t, cache, isolation.For(isolation.EventPullRequest, true))
	if !strings.Contains(out, "gocache=["+cache+"-untrusted]") {
		t.Errorf("output = %q, want kiln's untrusted GOCACHE on a fork, never the trusted one (#142)", strings.TrimSpace(out))
	}
	if strings.Contains(out, "super-secret-value") {
		t.Error("a fork task read GITHUB_TOKEN")
	}
}

func TestWithoutAKilnCacheATaskInheritsGOCACHE(t *testing.T) {
	t.Setenv("GOCACHE", "/operator/cache")
	out := runWithCache(t, "", trusted)
	if freshcache.GoBuildFresh {
		if strings.Contains(out, "/operator/cache") {
			t.Errorf("output = %q, want the task's own GOCACHE on this platform", strings.TrimSpace(out))
		}
		return
	}
	if !strings.Contains(out, "gocache=[/operator/cache]") {
		t.Errorf("output = %q, want the operator's GOCACHE untouched", strings.TrimSpace(out))
	}
}
