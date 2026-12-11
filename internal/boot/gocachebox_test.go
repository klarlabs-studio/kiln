package boot

import (
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/gocache"
	"go.klarlabs.de/kiln/internal/infrastructure/prove"
	"go.klarlabs.de/kiln/internal/infrastructure/publish"
)

// Each box gets its own Go build cache under the kiln base, so one
// repository's builds never feed another repository's release (#142).
func TestTwoBoxesNeverShareAGoCache(t *testing.T) {
	base := filepath.Join(t.TempDir(), "go-build")
	caches := map[string]bool{}
	for _, name := range []string{"one", "two"} {
		repo := gittest.New(t)
		repo.Commit(name, "app.txt", name+"\n")
		e := env(t)
		e.GoCache = base

		got := build(t, repo.Dir, e).Env.GoCache
		if !strings.HasPrefix(got, base+string(filepath.Separator)) {
			t.Fatalf("box cache %q is not under the kiln base %q", got, base)
		}
		for _, dir := range []string{got, gocache.UntrustedDir(got)} {
			if !gocache.Owned(dir) {
				t.Errorf("%s was not claimed", dir)
			}
		}
		caches[got] = true
	}
	if len(caches) != 2 {
		t.Errorf("two boxes share one cache: %v", caches)
	}
}

// The same clone gets the same cache on every boot: a box keeps its warm
// cache across restarts.
func TestABoxKeepsItsGoCacheAcrossBoots(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.GoCache = filepath.Join(t.TempDir(), "go-build")

	if a, b := build(t, repo.Dir, e).Env.GoCache, build(t, repo.Dir, e).Env.GoCache; a != b {
		t.Errorf("the cache moved between boots: %s, then %s", a, b)
	}
}

// The signed release build reads the trusted cache, never the one fork and
// pull request gates write (#142).
func TestTheReleaseBuildCacheIsNotTheUntrustedOne(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.GoCache = filepath.Join(t.TempDir(), "go-build")
	deps := build(t, repo.Dir, e)

	releaser, ok := deps.Engine.ReleasePublisher.(*publish.Goreleaser)
	if !ok {
		t.Fatalf("release publisher is %T", deps.Engine.ReleasePublisher)
	}
	prover, ok := deps.Engine.Prover.(*prove.Warden)
	if !ok {
		t.Fatalf("prover is %T", deps.Engine.Prover)
	}
	if releaser.GoCache == "" || releaser.GoCache != prover.GoCache {
		t.Errorf("release cache %q, trusted gate cache %q: want the same box cache", releaser.GoCache, prover.GoCache)
	}
	if releaser.GoCache == gocache.UntrustedDir(prover.GoCache) {
		t.Error("the release build reads the untrusted cache")
	}
}
