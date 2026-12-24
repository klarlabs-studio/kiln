package publish

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// notBuilding are the commands a publish starts that build nothing it ships:
// git's worktree, cosign's signatures, and docker's push and inspect. Every
// other command a publish starts must run with the run's fresh caches; a new
// one that does not fails TestEveryBuildAPublishStartsHasFreshCaches.
// The publish's own builder is made, listed and removed by commands that
// build nothing; its builds are checked like any other.
var notBuilding = []string{"git ", "cosign ", "docker push ", "docker image inspect ",
	"docker buildx ls ", "docker buildx create ", "docker buildx rm "}

func isFresh(t *testing.T, c execx.Cmd, parent string) bool {
	t.Helper()
	get := func(name string) string {
		v := ""
		for _, kv := range c.Env {
			if k, val, ok := strings.Cut(kv, "="); ok && k == name {
				v = val
			}
		}
		return v
	}
	mod := get("GOMODCACHE")
	return get("GOENV") == "off" && strings.HasPrefix(mod, filepath.Join(parent, "kiln-fresh-")) &&
		strings.HasPrefix(get("CARGO_HOME"), filepath.Join(parent, "kiln-fresh-")) &&
		strings.HasPrefix(get("npm_config_cache"), filepath.Join(parent, "kiln-fresh-"))
}

func publishAll(t *testing.T, parent string) []execx.Cmd {
	t.Helper()
	var calls []execx.Cmd

	repo, head, fake := releaseRepo(t, signingConfig)
	g := NewGoreleaser(fake, obs.Discard(), "tok", false)
	g.FreshDir = parent
	if _, err := g.Publish(t.Context(), ports.PublishRequest{
		RepoDir: repo.Dir, SHA: head, Ref: "refs/tags/v1.4.0", Artifact: binariesArtifact(),
	}); err != nil {
		t.Fatalf("release: %v\n%s", err, fake.Transcript())
	}
	calls = append(calls, fake.Calls()...)

	img := gittest.New(t)
	imgHead := img.Commit("first", "Dockerfile", "FROM scratch\n")
	for _, platforms := range [][]string{{"linux/amd64"}, {"linux/amd64", "linux/arm64"}} {
		df := dockerFake(t)
		df.On("docker buildx build", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
			if !slices.Contains(c.Args, "--metadata-file") {
				return execx.Result{}, nil // one platform: loaded, pushed, inspected
			}
			payload, _ := json.Marshal(map[string]string{"containerimage.digest": digest})
			return execx.Result{}, os.WriteFile(metadataPath(c.Args), payload, 0o600)
		}})
		art := cfg(config.TagSHA, config.TagSemver)
		art.Platforms = platforms
		d := newPublisher(df)
		d.FreshDir = parent
		if _, err := d.Publish(t.Context(), ports.PublishRequest{
			RepoDir: img.Dir, SHA: imgHead, Ref: "refs/tags/v1.0.0", Artifact: art,
		}); err != nil {
			t.Fatalf("image %v: %v\n%s", platforms, err, df.Transcript())
		}
		calls = append(calls, df.Calls()...)
	}
	return calls
}

// Every command a publishing run starts to build what it ships runs with
// that run's own empty caches and no per-user tool configuration. The list
// above names what builds nothing; anything else without the set fails here.
func TestEveryBuildAPublishStartsHasFreshCaches(t *testing.T) {
	parent := t.TempDir()
	built := map[string]bool{}
	for _, c := range publishAll(t, parent) {
		line := c.String() + " "
		if slices.ContainsFunc(notBuilding, func(p string) bool { return strings.HasPrefix(line, p) }) {
			continue
		}
		if !isFresh(t, c, parent) {
			t.Errorf("%s ran without the run's fresh caches", c.String())
		}
		for _, b := range []string{"goreleaser release", "docker buildx build"} {
			if strings.HasPrefix(line, b+" ") {
				built[b] = true
			}
		}
	}
	for _, b := range []string{"goreleaser release", "docker buildx build"} {
		if !built[b] {
			t.Errorf("%s never ran: the test no longer covers it", b)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(parent, "kiln-fresh-*")); len(left) != 0 {
		t.Errorf("sets left behind: %v", left)
	}
}

// The set is removed when the publish ends, whether the build failed or the
// run was cancelled.
func TestTheSetIsRemovedOnFailureAndCancellation(t *testing.T) {
	for name, fail := range map[string]func(context.CancelFunc) (execx.Result, error){
		"a failed build": func(context.CancelFunc) (execx.Result, error) {
			return execx.Result{ExitCode: 1}, &execx.ExitError{Cmd: "goreleaser release", Code: 1}
		},
		"a cancelled run": func(cancel context.CancelFunc) (execx.Result, error) {
			cancel()
			return execx.Result{}, context.Canceled
		},
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			repo, head, fake := releaseRepo(t, signingConfig)
			saw := ""
			fake.On("goreleaser release", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
				for _, kv := range c.Env {
					if v, ok := strings.CutPrefix(kv, "GOMODCACHE="); ok {
						saw = v
					}
				}
				return fail(cancel)
			}})
			g := NewGoreleaser(fake, obs.Discard(), "tok", false)
			g.FreshDir = parent
			if _, err := g.Publish(ctx, ports.PublishRequest{
				RepoDir: repo.Dir, SHA: head, Ref: "refs/tags/v1.4.0", Artifact: binariesArtifact(),
			}); err == nil {
				t.Fatal("the publish succeeded")
			}
			if saw == "" {
				t.Fatal("the build never ran with a set")
			}
			if _, err := os.Stat(saw); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s is still there: %v", saw, err)
			}
		})
	}
}

// A publish whose set cannot be made fails, before anything is built: it
// never falls back to the caches earlier runs wrote.
func TestAPublishWithoutItsSetFailsAndBuildsNothing(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	repo, head, fake := releaseRepo(t, signingConfig)
	g := NewGoreleaser(fake, obs.Discard(), "tok", false)
	g.FreshDir = notADir
	if _, err := g.Publish(t.Context(), ports.PublishRequest{
		RepoDir: repo.Dir, SHA: head, Ref: "refs/tags/v1.4.0", Artifact: binariesArtifact(),
	}); err == nil || !strings.Contains(err.Error(), "fresh caches") {
		t.Errorf("err = %v, want the publish refused for want of its fresh caches", err)
	}
	if fake.Find("goreleaser release") != nil {
		t.Error("goreleaser ran without fresh caches")
	}

	img := gittest.New(t)
	imgHead := img.Commit("first", "Dockerfile", "FROM scratch\n")
	df := dockerFake(t)
	d := newPublisher(df)
	d.FreshDir = notADir
	if _, err := d.Publish(t.Context(), ports.PublishRequest{
		RepoDir: img.Dir, SHA: imgHead, Ref: "refs/tags/v1.0.0", Artifact: cfg(config.TagSHA, config.TagSemver),
	}); err == nil || !strings.Contains(err.Error(), "fresh caches") {
		t.Errorf("image: err = %v, want it refused", err)
	}
	if df.Find("docker buildx build") != nil {
		t.Error("docker built without fresh caches")
	}
}

// On macOS the release's Go build cache is fresh too; on Linux, where
// Landlock keeps runs without secrets off kiln's trusted Go build cache, the
// release keeps using it (an open choice for the owner: ADR 0019).
func TestTheGoBuildCacheIsFreshOnMacOSOnly(t *testing.T) {
	for _, macOS := range []bool{true, false} {
		old := freshGoBuild
		freshGoBuild = macOS
		parent := t.TempDir()
		repo, head, fake := releaseRepo(t, signingConfig)
		g := NewGoreleaser(fake, obs.Discard(), "tok", false)
		g.FreshDir, g.GoCache = parent, "/cache/kiln/go-build"
		_, err := g.Publish(t.Context(), ports.PublishRequest{
			RepoDir: repo.Dir, SHA: head, Ref: "refs/tags/v1.4.0", Artifact: binariesArtifact(),
		})
		freshGoBuild = old
		if err != nil {
			t.Fatal(err)
		}
		gocache := ""
		for _, kv := range fake.Find("goreleaser release").Env {
			if v, ok := strings.CutPrefix(kv, "GOCACHE="); ok {
				gocache = v
			}
		}
		if fresh := strings.HasPrefix(gocache, filepath.Join(parent, "kiln-fresh-")); fresh != macOS {
			t.Errorf("macOS %v: GOCACHE = %q", macOS, gocache)
		}
		if !macOS && gocache != "/cache/kiln/go-build" {
			t.Errorf("Linux: GOCACHE = %q, want kiln's trusted cache", gocache)
		}
	}
}

// keepTrustedGoBuild has a test see a release keep kiln's trusted Go build
// cache, as it does on Linux, whatever the machine running the test.
func keepTrustedGoBuild(t *testing.T) {
	t.Helper()
	old := freshGoBuild
	freshGoBuild = false
	t.Cleanup(func() { freshGoBuild = old })
}

// The fresh caches come on top of what the build inherits, never instead of
// it: an image build without build secrets keeps PATH, HOME, DOCKER_HOST,
// DOCKER_CONFIG and the registry login (#338 local review, bug 1).
func TestEveryBuildKeepsTheEnvironmentItInherits(t *testing.T) {
	t.Setenv("KILN_TEST_INHERITED", "marker")
	for _, c := range publishAll(t, t.TempDir()) {
		line := c.String() + " "
		for _, b := range []string{"goreleaser release ", "docker build ", "docker buildx build "} {
			if !strings.HasPrefix(line, b) {
				continue
			}
			if !slices.Contains(c.Env, "PATH="+os.Getenv("PATH")) || !slices.Contains(c.Env, "KILN_TEST_INHERITED=marker") {
				t.Errorf("%s lost the inherited environment (PATH or the marker)", strings.TrimSpace(b))
			}
		}
	}
}
