package boot

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
)

// A trusted run waits while a container can write what it reads (#262):
// beside the clone, the user's git configuration, the guards' records and
// kiln's cache, where the sweep keeps its own.
func TestTheContainerGuardWatchesWhatTheOtherGuardsDo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	t.Setenv("DOCKER_HOST", "unix:///srv/engine/docker.sock")
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	deps := build(t, repo.Dir, e)

	g, ok := deps.Engine.Containers.(*containerguard.Guard)
	if !ok || g.Paths == nil {
		t.Fatalf("Containers = %#v, want a container guard that knows the watched paths", deps.Engine.Containers)
	}
	if want := (containerguard.Engine{Host: "unix:///srv/engine/docker.sock", Declared: true}); g.Engine != want {
		t.Errorf("Engine = %+v, want the box's DOCKER_HOST pinned, %+v: a declared engine that cannot be reached refuses", g.Engine, want)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	paths := g.Paths()
	for _, want := range []string{
		filepath.Join(home, ".gitconfig"), e.GitGuardDir, e.ToolGuardDir, filepath.Join(cache, "kiln"),
	} {
		if !slices.Contains(paths, want) {
			t.Errorf("the container guard does not watch %s: %q", want, paths)
		}
	}
}

// Boot takes the engine from the unit alone (#268 re-review): a DOCKER_HOST
// that is not the one kiln box install recorded refuses, and so does a box
// unit with no record; boot never resolves a docker context instead.
func TestBootTakesTheEngineTheUnitRecorded(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "")
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	for name, c := range map[string]struct {
		host, record, tick string
		unresolved         bool
	}{
		"recorded":     {"unix:///srv/colima/docker.sock", "unix:///srv/colima/docker.sock", "5m0s", false},
		"host changed": {"unix:///var/run/docker.sock", "unix:///srv/colima/docker.sock", "5m0s", true},
		"no record":    {"", "", "5m0s", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DOCKER_HOST", c.host)
			t.Setenv(containerguard.RecordVar, c.record)
			t.Setenv("KILN_TICK_EVERY", c.tick)
			deps := build(t, repo.Dir, env(t))
			g := deps.Engine.Containers.(*containerguard.Guard)
			if got := g.Engine.Unresolved != ""; got != c.unresolved {
				t.Errorf("Engine = %+v, want unresolved: %v", g.Engine, c.unresolved)
			}
			if !c.unresolved && (g.Engine.Host != c.record || !g.Engine.Declared) {
				t.Errorf("Engine = %+v, want the recorded %s, declared", g.Engine, c.record)
			}
		})
	}
}
