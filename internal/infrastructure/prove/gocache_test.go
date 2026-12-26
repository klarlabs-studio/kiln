package prove

import (
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/freshcache"
)

// `go test -race` under the gate is what grew the operator's Go cache by
// ~35 GB in twelve hours. With a kiln cache configured, every child the gate
// starts writes there instead — on a trusted run, which otherwise inherits.
// On macOS a trusted gate builds with a Go build cache of its own (#339),
// which no run without secrets could have written: kiln's is not used.
func TestATrustedGateUsesKilnsGoCache(t *testing.T) {
	t.Setenv("HOME", "/home/build")
	fake := fakeRepo()
	w := NewWarden(fake, "warden", "nox")
	w.GoCache = "/cache/kiln/go-build"

	_ = w.Prove(t.Context(), ports.ProveRequest{RepoDir: "/repo", SHA: "abc123", Policy: trusted, Nox: true})

	for _, name := range []string{"warden run pre-push", "nox scan"} {
		cmd := fake.Find(name)
		if cmd == nil {
			t.Fatalf("%s not run: %s", name, fake.Transcript())
		}
		gocache := envValue(cmd.Env, "GOCACHE")
		switch {
		case freshcache.GoBuildFresh && !strings.Contains(gocache, freshcache.Prefix):
			t.Errorf("%s: GOCACHE = %q, want the run's own on this platform", name, gocache)
		case !freshcache.GoBuildFresh && gocache != "/cache/kiln/go-build":
			t.Errorf("%s did not get kiln's GOCACHE: %q", name, gocache)
		}
		// Rebuilding the environment must not drop the inheritance.
		if !slices.Contains(cmd.Env, "HOME=/home/build") {
			t.Errorf("%s lost the inherited environment", name)
		}
	}
}

// A fork's scrubbed environment gets kiln's untrusted cache, and still no
// secrets: without one a fork build would fall back to the operator's cache.
func TestAForkGateUsesKilnsGoCacheWithoutSecrets(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_secret")
	fake := fakeRepo()
	w := NewWarden(fake, "warden", "nox")
	w.GoCache = "/cache/kiln/go-build"

	_ = w.Prove(t.Context(), ports.ProveRequest{RepoDir: "/repo", SHA: "abc123", Policy: untrusted})

	cmd := fake.Find("warden run pre-push")
	if cmd == nil {
		t.Fatalf("gate not run: %s", fake.Transcript())
	}
	// Its own cache, never the one signed builds read: a fork's gate could
	// otherwise plant compiled outputs a release later links (#142).
	if !slices.Contains(cmd.Env, "GOCACHE=/cache/kiln/go-build-untrusted") {
		t.Errorf("a fork gate did not get kiln's untrusted GOCACHE: %v", cmd.Env)
	}
	for _, kv := range cmd.Env {
		name, _, _ := strings.Cut(kv, "=")
		if execx.IsSecretVar(name) {
			t.Errorf("fork run can see a credential: %s", name)
		}
	}
}

// With no kiln cache, a trusted gate keeps the operator's GOCACHE where its
// build cache is not its own (Linux), and builds with its own where it is.
func TestWithoutAKilnCacheATrustedGateStillInherits(t *testing.T) {
	t.Setenv("GOCACHE", "/operator/cache")
	fake := fakeRepo()
	_ = NewWarden(fake, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted,
	})
	cmd := fake.Find("warden run pre-push")
	if cmd == nil {
		t.Fatalf("gate not run: %s", fake.Transcript())
	}
	if got := envValue(cmd.Env, "GOCACHE"); freshcache.GoBuildFresh == (got == "/operator/cache") {
		t.Errorf("GOCACHE = %q with GoBuildFresh %v", got, freshcache.GoBuildFresh)
	}
}
