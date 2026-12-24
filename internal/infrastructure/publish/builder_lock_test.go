package publish

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// heldAt records how many commands had run when the lock was taken and
// when it was given back.
type heldAt struct {
	f              *execx.Fake
	taken, release int
}

func (h *heldAt) Take(context.Context, string, time.Duration, func(error)) (ports.BuildSlot, error) {
	h.taken = len(h.f.Calls())
	return releaseAt{h}, nil
}

type releaseAt struct{ h *heldAt }

func (r releaseAt) Release() error { r.h.release = len(r.h.f.Calls()); return nil }

func publishWith(t *testing.T, p *Docker, art config.Artifact) error {
	t.Helper()
	repo := gittest.New(t)
	head := repo.Commit("first", "Dockerfile", "FROM scratch\n")
	_, err := pinnedTo(p, repo.Dir).Publish(t.Context(), ports.PublishRequest{
		RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Remote: "origin", Artifact: art,
	})
	return err
}

func createArgs(t *testing.T, f *execx.Fake) []string {
	t.Helper()
	c := f.Find("docker buildx create")
	if c == nil {
		t.Fatalf("no builder was created:\n%s", f.Transcript())
	}
	return c.Args
}

// The publish holds the lock from before its builder is made until it is
// removed: a trusted run's start checks never run beside it.
func TestAPublishHoldsThePublishLockWhileItsBuilderLives(t *testing.T) {
	fake := dockerFake(t)
	h := &heldAt{f: fake, taken: -1, release: -1}
	p := newPublisher(fake)
	p.PublishLock = h
	if err := publishWith(t, p, cfg(config.TagSHA, config.TagLatest)); err != nil {
		t.Fatalf("Publish: %v\n%s", err, fake.Transcript())
	}
	own := builderNamed(t, fake)
	if h.taken < 0 || h.taken > position(fake, "docker buildx create") {
		t.Errorf("the lock was taken at command %d, after the builder was made (%d)", h.taken, position(fake, "docker buildx create"))
	}
	if h.release <= position(fake, "docker buildx rm "+own) {
		t.Errorf("the lock was given back at command %d, before the builder was removed", h.release)
	}
}

// The builder runs the pinned BuildKit image and is never restarted by the
// engine: a builder whose publish died stays stopped until removed.
func TestTheBuilderRunsThePinnedImageAndIsNeverRestarted(t *testing.T) {
	fake := dockerFake(t)
	if err := publishImage(t, fake, cfg(config.TagSHA, config.TagLatest)); err != nil {
		t.Fatal(err)
	}
	args := strings.Join(createArgs(t, fake), " ")
	for _, want := range []string{"--driver-opt restart-policy=no", "--driver-opt image=" + DefaultBuildKitImage} {
		if !strings.Contains(args, want) {
			t.Errorf("docker %s: want %q", args, want)
		}
	}
}

// KILN_BUILDKIT_IMAGE replaces the pin only with another digest: an image
// named by its tag alone fails the publish before any builder is made.
func TestAnotherBuildKitImageNeedsADigest(t *testing.T) {
	const digest = "registry.example/buildkit:v0.30.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for image, ok := range map[string]bool{
		digest:                     true,
		"moby/buildkit:latest":     false,
		"moby/buildkit@sha256:abc": false,
		"moby/buildkit:v1 --privileged@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": false,
	} {
		fake := dockerFake(t)
		p := newPublisher(fake)
		p.BuildKitImage = image
		err := publishWith(t, p, cfg(config.TagSHA, config.TagLatest))
		switch {
		case ok && err != nil:
			t.Errorf("%s: %v", image, err)
		case ok && !slices.Contains(createArgs(t, fake), "image="+image):
			t.Errorf("%s was not the builder's image: %v", image, createArgs(t, fake))
		case !ok && (err == nil || !strings.Contains(err.Error(), "KILN_BUILDKIT_IMAGE")):
			t.Errorf("%s: err = %v, want a refusal naming KILN_BUILDKIT_IMAGE", image, err)
		case !ok && fake.Ran("docker buildx create"):
			t.Errorf("%s: a builder was made", image)
		}
	}
}

// At a trusted start, inside the lock, every builder kiln's publishes made
// goes, live pid or not, with its container and state volume, and nothing
// else on the engine.
func TestRemoveAllRemovesEveryPublishBuilderAndWhatItLeft(t *testing.T) {
	const a, b = builderPrefix + "1-0a1b2c3d", builderPrefix + "4242-4e5f6a7b"
	fake := execx.NewFake().
		On("docker buildx ls", execx.Response{Stdout: strings.Join([]string{"default", a, b, "kiln-publishing", "mine"}, "\n") + "\n"}).
		On("docker ps", execx.Response{Stdout: "buildx_buildkit_" + a + "0\nbuildx_buildkit_" + builderPrefix + "7-00ff00ff0\nbuildx_buildkit_mine0\npostgres\n"}).
		On("docker volume ls", execx.Response{Stdout: "buildx_buildkit_" + b + "0_state\nbuildx_buildkit_mine0_state\npgdata\n"})
	if err := (Builders{Runner: fake, Docker: "docker", Log: obs.Discard()}).RemoveAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"docker buildx rm " + a, "docker buildx rm " + b,
		"docker rm -f buildx_buildkit_" + a + "0", "docker rm -f buildx_buildkit_" + builderPrefix + "7-00ff00ff0",
		"docker volume rm -f buildx_buildkit_" + b + "0_state",
	} {
		if !fake.Ran(want) {
			t.Errorf("not run: %s\n%s", want, fake.Transcript())
		}
	}
	for _, c := range fake.Calls() {
		if s := c.String(); strings.Contains(s, "mine") && strings.Contains(s, " rm") || strings.Contains(s, "postgres") && strings.Contains(s, " rm") || strings.Contains(s, "rm -f pgdata") {
			t.Errorf("removed what is not a publish's: %s", s)
		}
	}

	failing := execx.NewFake().On("docker buildx ls", execx.Response{ExitCode: 1, Stderr: "no engine"})
	if err := (Builders{Runner: failing, Docker: "docker", Log: obs.Discard()}).RemoveAll(t.Context()); err == nil || errors.Is(err, context.Canceled) {
		t.Errorf("a listing that failed = %v, want its error", err)
	}
}

// Without docker, or with its engine down, there is nothing to remove: no
// error, so a trusted start logs no warning. A real failure still errs.
func TestRemoveAllHasNothingToRemoveWithoutAnEngine(t *testing.T) {
	missing := execx.NewFake()
	missing.Missing = map[string]bool{"docker": true}
	if err := (Builders{Runner: missing, Docker: "docker", Log: obs.Discard()}).RemoveAll(t.Context()); err != nil || len(missing.Calls()) != 0 {
		t.Errorf("without docker = %v after %d command(s), want nothing", err, len(missing.Calls()))
	}
	// As the real CLI answers with no engine: buildx lists its own records
	// and exits 0; only a command that asks the engine fails.
	for _, stderr := range []string{
		"failed to connect to the docker API at unix:///nowhere/docker.sock; check if the path is correct and if the daemon is running",
		"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?",
	} {
		down := execx.NewFake().
			On("docker buildx ls", execx.Response{Stdout: "default\n" + builderPrefix + "1-0a1b2c3d\n"}).
			On("docker ps", execx.Response{ExitCode: 1, Stderr: stderr}).
			On("docker volume", execx.Response{ExitCode: 1, Stderr: stderr}).
			On("docker buildx rm", execx.Response{ExitCode: 1, Stderr: stderr})
		if err := (Builders{Runner: down, Docker: "docker", Log: obs.Discard()}).RemoveAll(t.Context()); err != nil {
			t.Errorf("engine down = %v, want nothing to remove", err)
		}
		for _, c := range down.Calls() {
			if strings.Contains(c.String(), " rm ") {
				t.Errorf("tried to remove with no engine: %s", c.String())
			}
		}
	}
}

// deadlines records whether each command ran under a deadline, and how far.
type deadlines struct {
	*execx.Fake
	longest time.Duration
	none    bool
}

func (d *deadlines) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	dl, ok := ctx.Deadline()
	if !ok {
		d.none = true
	} else if left := time.Until(dl); left > d.longest {
		d.longest = left
	}
	return d.Fake.Run(ctx, c)
}

// RemoveAll runs while its caller holds the publish lock: a docker CLI that
// hangs must not hold every build of the boxes. Its own bound, as the
// container guard's, whatever the caller's context.
func TestRemoveAllIsBounded(t *testing.T) {
	r := &deadlines{Fake: execx.NewFake()}
	if err := (Builders{Runner: r, Docker: "docker", Log: obs.Discard()}).RemoveAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.none || r.longest > removeAllTimeout || removeAllTimeout > time.Minute {
		t.Errorf("commands ran without a bound (none=%v, longest %s, bound %s)", r.none, r.longest, removeAllTimeout)
	}
}

// A publish whose builder name cannot be made never takes the lock, so it
// cannot keep it.
func TestABuilderThatCannotBeNamedKeepsNoLock(t *testing.T) {
	fake := dockerFake(t)
	h := &heldAt{f: fake, taken: -1, release: -1}
	read := readRandom
	readRandom = func([]byte) (int, error) { return 0, errors.New("no entropy") }
	t.Cleanup(func() { readRandom = read })
	p := newPublisher(fake)
	p.PublishLock = h
	if err := publishWith(t, p, cfg(config.TagSHA, config.TagLatest)); err == nil {
		t.Fatal("a publish without a builder name succeeded")
	}
	if h.taken >= 0 && h.release < 0 {
		t.Error("the lock was taken and kept")
	}
}
