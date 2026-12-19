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
