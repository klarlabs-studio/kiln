package publish

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// builderNamed is the name a `docker buildx create` in the transcript gave.
func builderNamed(t *testing.T, f *execx.Fake) string {
	t.Helper()
	c := f.Find("docker buildx create")
	if c == nil {
		t.Fatalf("no builder of its own was created:\n%s", f.Transcript())
	}
	i := slices.Index(c.Args, "--name")
	if i < 0 || i+1 >= len(c.Args) || !strings.HasPrefix(c.Args[i+1], builderPrefix) {
		t.Fatalf("builder created without a %s name: %s", builderPrefix, c.String())
	}
	return c.Args[i+1]
}

// position is where the first command starting with prefix ran, or -1.
func position(f *execx.Fake, prefix string) int {
	for i, c := range f.Calls() {
		if strings.HasPrefix(c.String(), prefix) {
			return i
		}
	}
	return -1
}

func publishImage(t *testing.T, f *execx.Fake, art config.Artifact) error {
	t.Helper()
	repo := gittest.New(t)
	head := repo.Commit("first", "Dockerfile", "FROM scratch\n")
	_, err := pinnedTo(newPublisher(f), repo.Dir).Publish(t.Context(), ports.PublishRequest{
		RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Remote: "origin", Artifact: art,
	})
	return err
}

// Publishing builds start without earlier build state: each publish builds
// on a builder of its own, made for it with the docker-container driver and
// removed after it, and never on the shared one.
func TestEachPublishBuildsOnABuilderOfItsOwnAndRemovesIt(t *testing.T) {
	for name, platforms := range map[string][]string{
		"one platform":  {"linux/amd64"},
		"two platforms": {"linux/amd64", "linux/arm64"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := dockerFake(t)
			fake.On("docker buildx build", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
				if i := slices.Index(c.Args, "--metadata-file"); i >= 0 {
					_ = os.WriteFile(c.Args[i+1], []byte(`{"containerimage.digest":"`+digest+`"}`), 0o600)
				}
				return execx.Result{}, nil
			}})
			art := cfg(config.TagSHA, config.TagLatest)
			art.Platforms = platforms
			if err := publishImage(t, fake, art); err != nil {
				t.Fatalf("Publish: %v\n%s", err, fake.Transcript())
			}

			own := builderNamed(t, fake)
			create := fake.Find("docker buildx create")
			if !strings.Contains(create.String(), "--driver docker-container") {
				t.Errorf("builder not on the docker-container driver: %s", create.String())
			}
			builds := 0
			for _, c := range fake.Calls() {
				s := c.String()
				if strings.HasPrefix(s, "docker build ") || strings.HasPrefix(s, "docker buildx build ") {
					builds++
					if !strings.Contains(s, "--builder "+own) {
						t.Errorf("a build not on the publish's own builder: %s", s)
					}
				}
			}
			if builds == 0 {
				t.Fatalf("nothing was built:\n%s", fake.Transcript())
			}
			if len(platforms) == 1 && !strings.Contains(fake.Find("docker buildx build").String(), "--load") {
				t.Error("a one-platform build must load the image for the push that follows")
			}
			rm := position(fake, "docker buildx rm "+own)
			if rm < 0 {
				t.Fatalf("the builder was not removed:\n%s", fake.Transcript())
			}
			if rm < position(fake, "docker buildx build") || rm < position(fake, "docker buildx create") {
				t.Errorf("the builder was removed before it was used:\n%s", fake.Transcript())
			}
		})
	}
}

// A builder that cannot be made fails the publish: it never falls back to
// the shared builder.
func TestAPublishWhoseBuilderCannotBeMadeFailsAndBuildsNothing(t *testing.T) {
	fake := dockerFake(t).On("docker buildx create", execx.Response{ExitCode: 1, Stderr: "driver not available"})
	err := publishImage(t, fake, cfg(config.TagSHA, config.TagLatest))
	if err == nil || !strings.Contains(err.Error(), "builder of its own") {
		t.Fatalf("err = %v, want a failure naming the publish's own builder", err)
	}
	for _, c := range fake.Calls() {
		if s := c.String(); strings.HasPrefix(s, "docker build ") || strings.HasPrefix(s, "docker buildx build ") ||
			strings.HasPrefix(s, "docker push ") {
			t.Errorf("ran %q without a builder of its own", s)
		}
	}
}

// A failed or cancelled build still removes the builder.
func TestAFailedOrCancelledBuildStillRemovesTheBuilder(t *testing.T) {
	for name, r := range map[string]execx.Response{
		"failed":    {ExitCode: 1, Stderr: "RUN step failed"},
		"cancelled": {Err: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			fake := dockerFake(t).On("docker buildx build", r)
			if err := publishImage(t, fake, cfg(config.TagSHA, config.TagLatest)); err == nil {
				t.Fatal("a failed build published")
			}
			if own := builderNamed(t, fake); !fake.Ran("docker buildx rm " + own) {
				t.Errorf("the builder outlived the publish:\n%s", fake.Transcript())
			}
		})
	}
}

// A publish that crashed left its builder behind: the next publish removes
// it, and only builders kiln made for a publish whose process is gone.
func TestTheNextPublishRemovesACrashedPublishsBuilder(t *testing.T) {
	dead := builderPrefix + "999999-0a1b2c3d"
	live := fmt.Sprintf("%s%d-4e5f6a7b", builderPrefix, os.Getpid())
	fake := dockerFake(t).On("docker buildx ls", execx.Response{
		Stdout: strings.Join([]string{"default", "desktop-linux", dead, live, "kiln-publishing", "kiln-publish-x", "mine"}, "\n") + "\n",
	})
	alive := processAlive
	processAlive = func(pid int) bool { return pid != 999999 }
	t.Cleanup(func() { processAlive = alive })

	if err := publishImage(t, fake, cfg(config.TagSHA, config.TagLatest)); err != nil {
		t.Fatalf("Publish: %v\n%s", err, fake.Transcript())
	}
	if !fake.Ran("docker buildx rm " + dead) {
		t.Errorf("the crashed publish's builder was left:\n%s", fake.Transcript())
	}
	own := builderNamed(t, fake)
	for _, c := range fake.Calls() {
		s := c.String()
		if !strings.HasPrefix(s, "docker buildx rm ") {
			continue
		}
		if name := strings.TrimPrefix(s, "docker buildx rm "); name != dead && name != own {
			t.Errorf("removed %q, which is not a crashed publish's builder", name)
		}
	}
	if position(fake, "docker buildx rm "+dead) > position(fake, "docker buildx create") {
		t.Error("the leftover was removed after the new builder was made, not before")
	}
}

// A repository releasing through goreleaser builds its images on the
// publish's own builder too: goreleaser and what it starts get it as
// BUILDX_BUILDER. A release that builds no image makes no builder, and names
// one that does not exist, so a docker build it starts anyway fails.
func TestAGoreleaserReleaseBuildsImagesOnTheOwnBuilder(t *testing.T) {
	for name, c := range map[string]struct {
		config  string
		builder bool
	}{
		"dockers":       {config: "dockers:\n  - image_templates: [ghcr.io/o/x]\n", builder: true},
		"dockers_v2":    {config: "dockers_v2:\n  - images: [ghcr.io/o/x]\n", builder: true},
		"a buildx hook": {config: "before:\n  hooks:\n    - buildx bake --push\n", builder: true},
		"no docker":     {config: "release:\n  draft: true\n"},
	} {
		t.Run(name, func(t *testing.T) {
			fake, err := releaseWith(t, c.config, nil)
			if err != nil {
				t.Fatalf("Publish: %v\n%s", err, fake.Transcript())
			}
			rel := fake.Find("goreleaser release")
			env := envOf(rel.Env, "BUILDX_BUILDER")
			if !c.builder {
				if fake.Ran("docker buildx create") {
					t.Error("a release without images made a builder")
				}
				if env != noBuilder {
					t.Errorf("BUILDX_BUILDER = %q, want %q, a builder that does not exist", env, noBuilder)
				}
				return
			}
			own := builderNamed(t, fake)
			if env != own {
				t.Errorf("BUILDX_BUILDER = %q, want the release's own builder %q", env, own)
			}
			if !strings.Contains(fake.Find("docker buildx create").String(), "default-load=true") {
				t.Error("goreleaser pushes what docker build loaded: the builder must load by default")
			}
			if position(fake, "docker buildx rm "+own) < position(fake, "goreleaser release") {
				t.Errorf("the builder was not removed after the release:\n%s", fake.Transcript())
			}
		})
	}
}

// A release that needs a builder and cannot get one fails before goreleaser
// runs.
func TestAGoreleaserReleaseWhoseBuilderCannotBeMadeFails(t *testing.T) {
	fake, err := releaseWith(t, "dockers:\n  - image_templates: [ghcr.io/o/x]\n", func(f *execx.Fake) {
		f.On("docker buildx create", execx.Response{ExitCode: 1})
	})
	if err == nil || !errors.Is(err, errNoOwnBuilder) {
		t.Fatalf("err = %v, want errNoOwnBuilder", err)
	}
	if fake.Ran("goreleaser release") {
		t.Error("goreleaser ran without a builder of its own")
	}
}

func envOf(env []string, name string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == name {
			v = val
		}
	}
	return v
}

// releaseWith releases v1.4.0 of a repository whose .goreleaser.yaml is the
// signing configuration plus extra; script adjusts the fake first.
func releaseWith(t *testing.T, extra string, script func(*execx.Fake)) (*execx.Fake, error) {
	t.Helper()
	repo, head, fake := releaseRepo(t, signingConfig+extra)
	if script != nil {
		script(fake)
	}
	g := NewGoreleaser(fake, obs.Discard(), "tok", false)
	_, err := g.Publish(t.Context(), ports.PublishRequest{
		RepoDir: repo.Dir, SHA: head, Ref: "refs/tags/v1.4.0", Artifact: binariesArtifact(),
	})
	return fake, err
}
