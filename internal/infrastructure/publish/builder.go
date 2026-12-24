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
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// builderPrefix names the BuildKit builders kiln makes for a publish:
// kiln-publish-<pid>-<random>. Only builders with this name are ever
// removed, and only once the process that made them is gone.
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
}

// openBuilder removes what crashed publishes left, then makes this
// publish's builder. load makes it load what it builds into the engine by
// default, for a release tool that pushes what `docker build` loaded.
func openBuilder(ctx context.Context, r execx.Runner, docker string, log ports.Logger, load bool) (*ownBuilder, error) {
	removeLeftovers(ctx, r, docker, log)
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return nil, fmt.Errorf("%w: %w", errNoOwnBuilder, err)
	}
	b := &ownBuilder{
		name:   builderPrefix + strconv.Itoa(os.Getpid()) + "-" + hex.EncodeToString(suffix),
		runner: r, docker: docker, log: log,
	}
	args := []string{"buildx", "create", "--driver", "docker-container", "--name", b.name, "--bootstrap"}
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
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), builderRemoveTimeout)
	defer cancel()
	if _, err := b.runner.Run(ctx, execx.Cmd{Name: b.docker, Args: []string{"buildx", "rm", b.name}}); err != nil {
		b.log.Warn("could not remove the publish's builder; the next publish removes it", "builder", b.name, "err", err)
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
