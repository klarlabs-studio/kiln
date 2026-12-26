package task_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/task"
)

// boxCaches points HOME at a stand-in for the box user's and sets no cache
// variable, so every tool's cache is its default there.
func boxCaches(t *testing.T) string {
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

const showCaches = `echo "mod=${GOMODCACHE:-${GOPATH:-$HOME/go}/pkg/mod}"
echo "cargo=${CARGO_HOME:-$HOME/.cargo}"
echo "npm=${npm_config_cache:-$HOME/.npm}"
echo "goenv=${GOENV:-}"`

// #339: a task with secrets, as a push's or a tag's, or a scheduled task
// that opens a pull request, builds with caches of its own, not the box's
// a run without secrets could have written; they are gone when it ends.
func TestATaskWithSecretsBuildsWithItsOwnCaches(t *testing.T) {
	for name, policy := range map[string]isolation.Policy{
		"a push's":                           isolation.For(isolation.EventPush, false),
		"a tag's":                            isolation.For(isolation.EventTag, false),
		"a scheduled one with a write token": {Secrets: true, Dependencies: true},
	} {
		t.Run(name, func(t *testing.T) {
			home := boxCaches(t)
			fresh := t.TempDir()
			r := task.New(execx.NewSystem())
			r.FreshDir = fresh
			var out strings.Builder
			res := r.Run(t.Context(), ports.TaskRequest{
				Name: "release-notes", Task: config.Task{Run: showCaches},
				Dir: t.TempDir(), Policy: policy, Output: &out,
			})
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
				k, v, _ := strings.Cut(line, "=")
				if k == "goenv" {
					if v != "off" {
						t.Errorf("GOENV = %q: the task reads the box user's go env file", v)
					}
					continue
				}
				if strings.HasPrefix(v, home) || !strings.HasPrefix(v, fresh) {
					t.Errorf("%s cache %q: want one of the task's own under %s", k, v, fresh)
				}
			}
			if left, _ := os.ReadDir(fresh); len(left) > 0 {
				t.Errorf("the task left its caches behind: %s", left[0].Name())
			}
		})
	}
}

// A cancelled task's caches are gone too.
func TestACancelledTasksCachesAreRemoved(t *testing.T) {
	boxCaches(t)
	fresh := t.TempDir()
	r := task.New(execx.NewSystem())
	r.FreshDir = fresh
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if m, _ := filepath.Glob(filepath.Join(fresh, "*", "go-mod", "started")); len(m) > 0 {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	res := r.Run(ctx, ports.TaskRequest{
		Name: "slow", Task: config.Task{Run: `: > "$GOMODCACHE/started"; sleep 30`},
		Dir: t.TempDir(), Policy: isolation.For(isolation.EventPush, false),
	})
	if res.Err == nil {
		t.Fatal("a cancelled task passed")
	}
	if left, _ := os.ReadDir(fresh); len(left) > 0 {
		t.Errorf("a cancelled task left its caches behind: %s", left[0].Name())
	}
}

// A task that cannot have caches of its own does not run on the box's.
func TestATaskThatCannotHaveItsOwnCachesDoesNotRun(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(t.TempDir(), "ran")
	r := task.New(execx.NewSystem())
	r.FreshDir = notADir
	res := r.Run(t.Context(), ports.TaskRequest{
		Name: "publish-docs", Task: config.Task{Run: ": > '" + ran + "'"},
		Dir: t.TempDir(), Policy: isolation.For(isolation.EventTag, false),
	})
	if res.Err == nil {
		t.Fatal("the task ran without caches of its own")
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the task's command ran on the box's caches")
	}
}

// A task without secrets gets no set: its scratch home holds its caches.
func TestATaskWithoutSecretsMakesNoSet(t *testing.T) {
	boxCaches(t)
	fresh := t.TempDir()
	r := task.New(execx.NewSystem())
	r.FreshDir = fresh
	var out strings.Builder
	res := r.Run(t.Context(), ports.TaskRequest{
		Name: "lint", Task: config.Task{Run: showCaches},
		Dir: t.TempDir(), Policy: isolation.For(isolation.EventPullRequest, true), Output: &out,
	})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if strings.Contains(out.String(), fresh) {
		t.Errorf("a task without secrets was given a set: %s", out.String())
	}
}
