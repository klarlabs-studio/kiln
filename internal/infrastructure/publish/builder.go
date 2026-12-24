package publish

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// builderPrefix names the BuildKit builders kiln makes for a publish:
// kiln-publish-<pid>-<random>. Only builders with this name are ever
// removed: by a publish once the process that made them is gone, and by a
// trusted start, which holds the publish lock, whatever their process.
const builderPrefix = "kiln-publish-"

// noBuilder is what BUILDX_BUILDER names for a release that builds no image:
// a builder that does not exist, so a docker build it starts anyway fails
// rather than building on the shared builder.
const noBuilder = "kiln-no-builder"

// errNoOwnBuilder reports a publish that could not make its own builder. It
// fails: a publish never builds on the shared builder instead.
var errNoOwnBuilder = errors.New("publish: could not make the publish's builder of its own")

// builderRemoveTimeout bounds the removal after a publish, which runs even
// when the publish was cancelled.
const builderRemoveTimeout = 2 * time.Minute

// processAlive says whether pid is a running process. A variable so a test
// can say which publishes crashed.
var processAlive = pidAlive

// ownBuilder is the BuildKit builder of one publish (#339).
//
// Publishing builds start without earlier build state: a builder of its own,
// on the docker-container driver, holds no build cache and no cache mounts
// from any earlier build, whichever builder that ran on. It is removed when
// the publish ends, however it ends.
type ownBuilder struct {
	name   string
	runner execx.Runner
	docker string
	log    ports.Logger
	// held is the publish lock, given back once the builder is removed.
	held ports.BuildSlot
}

// builderOpts are what a publisher sets for its builder: the lock it holds
// while the builder lives, and the image the builder runs.
type builderOpts struct {
	lock  PublishLock
	image string
}

// publishLockPoll is how often a publish waiting for the lock looks again.
const publishLockPoll = 2 * time.Second

// pinnedImage is an image named with its digest: no space, no option.
var pinnedImage = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*@sha256:[0-9a-f]{64}$`)

// buildKitImage is the image a builder runs: the override when it names a
// digest, kiln's pin when it is empty.
func buildKitImage(override string) (string, error) {
	switch {
	case override == "":
		return DefaultBuildKitImage, nil
	case pinnedImage.MatchString(override):
		return override, nil
	}
	return "", fmt.Errorf("%w: KILN_BUILDKIT_IMAGE must name the image with its digest (name@sha256:<64 hex>), got %q",
		errNoOwnBuilder, override)
}

// openBuilder removes what crashed publishes left, then makes this
// publish's builder. load makes it load what it builds into the engine by
// default, for a release tool that pushes what `docker build` loaded.
func openBuilder(ctx context.Context, r execx.Runner, docker string, log ports.Logger, load bool, opts builderOpts) (*ownBuilder, error) {
	image, err := buildKitImage(opts.image)
	if err != nil {
		return nil, err
	}
	// Named before the lock is taken: nothing after it returns early.
	suffix := make([]byte, 4)
	if _, err := readRandom(suffix); err != nil {
		return nil, fmt.Errorf("%w: %w", errNoOwnBuilder, err)
	}
	var held ports.BuildSlot
	if opts.lock != nil {
		held, err = opts.lock.Take(ctx, "publish "+strconv.Itoa(os.Getpid()), publishLockPoll, func(busy error) {
			log.Info("waiting for the publish lock", "busy", busy)
		})
		if err != nil {
			return nil, fmt.Errorf("%w: the publish lock: %w", errNoOwnBuilder, err)
		}
	}
	removeLeftovers(ctx, r, docker, log)
	b := &ownBuilder{
		name:   builderPrefix + strconv.Itoa(os.Getpid()) + "-" + hex.EncodeToString(suffix),
		runner: r, docker: docker, log: log, held: held,
	}
	// restart-policy=no: the driver's default restarts the builder with
	// the engine, so one whose publish died would run again unowned.
	args := []string{"buildx", "create", "--driver", "docker-container", "--name", b.name, "--bootstrap",
		"--driver-opt", "restart-policy=no", "--driver-opt", "image=" + image}
	if load {
		args = append(args, "--driver-opt", "default-load=true")
	}
	if _, err := r.Run(ctx, execx.Cmd{Name: docker, Args: args}); err != nil {
		// A builder half made (its record written, its container not
		// started) is removed too.
		b.Close()
		return nil, fmt.Errorf("%w (%s): %w", errNoOwnBuilder, b.name, err)
	}
	return b, nil
}

// Close removes the builder and its state, on a context of its own: a
// cancelled publish removes it too. A failure is logged; the next publish
// removes the leftover.
func (b *ownBuilder) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), builderRemoveTimeout)
	defer cancel()
	if _, err := b.runner.Run(ctx, execx.Cmd{Name: b.docker, Args: []string{"buildx", "rm", b.name}}); err != nil {
		b.log.Warn("could not remove the publish's builder; the next publish removes it", "builder", b.name, "err", err)
	}
	if b.held != nil {
		_ = b.held.Release()
	}
}

// leftoverName is a builder a publish made: its prefix, a pid and a suffix.
var leftoverName = regexp.MustCompile(`^` + regexp.QuoteMeta(builderPrefix) + `([0-9]+)-[0-9a-f]+$`)

// removeLeftovers removes the builders of publishes whose process is gone:
// a publish that crashed could not remove its own. Best effort, logged: a
// leftover holds state, but no publish builds on it.
func removeLeftovers(ctx context.Context, r execx.Runner, docker string, log ports.Logger) {
	res, err := r.Run(ctx, execx.Cmd{Name: docker, Args: []string{"buildx", "ls", "--format", "{{.Name}}"}})
	if err != nil {
		log.Debug("could not list builders to remove a crashed publish's", "err", err)
		return
	}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		name := strings.TrimSpace(line)
		m := leftoverName.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		pid, err := strconv.Atoi(m[1])
		if err != nil || processAlive(pid) {
			continue
		}
		if _, err := r.Run(ctx, execx.Cmd{Name: docker, Args: []string{"buildx", "rm", name}}); err != nil {
			log.Warn("could not remove a crashed publish's builder", "builder", name, "err", err)
		}
	}
}

// buildsImages says whether a goreleaser configuration builds container
// images, itself or through a hook: then the release gets a builder of its
// own. Read as text, generously: a false yes costs a builder, a false no
// fails the image build on the builder that does not exist.
var buildsImages = regexp.MustCompile(`(?m)^\s*(dockers|dockers_v2|docker_manifests|docker_digest)\s*:|buildx|docker\s+build`)

// PublishLock is the lock a publish holds while its builder lives
// (lock.PublishLock).
type PublishLock interface {
	Take(ctx context.Context, holder string, poll time.Duration, wait func(error)) (ports.BuildSlot, error)
}

// readRandom names a builder; a test makes it fail.
var readRandom = rand.Read

// removeAllTimeout bounds RemoveAll, as the container guard's own bound
// does its check: it runs while the publish lock is held, so a docker CLI
// that hangs must not hold every build of the boxes. The guard after it
// still decides.
const removeAllTimeout = 30 * time.Second

// DefaultBuildKitImage is the BuildKit image a publish's builder runs:
// buildx's own default, pinned by digest, so a moved tag or a planted local
// image of that name never builds a release. Raised with buildx's.
const DefaultBuildKitImage = "moby/buildkit:buildx-stable-1@sha256:806a47f64ca083ba5729962932a9a5221cce2caf09948e20e671161835091f0c"

// Builders removes what publishes left on the docker engine
// (ports.PublishBuilders).
type Builders struct {
	Runner execx.Runner
	Docker string
	Log    ports.Logger
}

// RemoveAll removes every builder kiln's publishes made, with its container
// and state volume, whatever its pid: the caller holds the publish lock, so
// none is live. Containers and volumes go by name too, for a builder whose
// record buildx lost. Every failure is returned; what stays, the container
// guard refuses.
//
// Without docker, or with its engine down, there is nothing to remove, and
// nothing is said.
func (b Builders) RemoveAll(ctx context.Context) error {
	if _, err := b.Runner.LookPath(b.Docker); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeAllTimeout)
	defer cancel()
	// The containers first: they ask the engine, which buildx's listing
	// does not (it reads its own records and exits 0 without an engine).
	const engineName = "buildx_buildkit_" + builderPrefix
	containers, err := b.list(ctx, "ps", "-a", "--filter", "name="+engineName, "--format", "{{.Names}}")
	if containerguard.EngineDown(err) {
		return nil
	}
	errs := []error{err}
	builders, err := b.list(ctx, "buildx", "ls", "--format", "{{.Name}}")
	errs = append(errs, err)
	for _, name := range builders {
		if leftoverName.MatchString(name) {
			errs = append(errs, b.remove(ctx, "buildx", "rm", name))
		}
	}
	for _, name := range containers {
		if strings.HasPrefix(name, engineName) {
			errs = append(errs, b.remove(ctx, "rm", "-f", name))
		}
	}
	volumes, err := b.list(ctx, "volume", "ls", "--filter", "name="+engineName, "--format", "{{.Name}}")
	errs = append(errs, err)
	for _, name := range volumes {
		if strings.HasPrefix(name, engineName) {
			errs = append(errs, b.remove(ctx, "volume", "rm", "-f", name))
		}
	}
	return errors.Join(errs...)
}

func (b Builders) list(ctx context.Context, args ...string) ([]string, error) {
	res, err := b.Runner.Run(ctx, execx.Cmd{Name: b.Docker, Args: args})
	if err != nil {
		return nil, fmt.Errorf("publish builders: docker %s: %w", args[0], err)
	}
	var names []string
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

func (b Builders) remove(ctx context.Context, args ...string) error {
	if _, err := b.Runner.Run(ctx, execx.Cmd{Name: b.Docker, Args: args}); err != nil {
		return fmt.Errorf("publish builders: remove %s: %w", args[len(args)-1], err)
	}
	return nil
}
