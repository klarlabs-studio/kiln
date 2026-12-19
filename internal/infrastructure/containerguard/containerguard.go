// Package containerguard keeps a trusted run from starting beside a
// container that can write what it reads (#262).
//
// A run without secrets can reach the box user's docker engine: connect(2)
// to its socket is not confined. `docker run -d -v <clone>:/x …` then runs
// in the engine's VM, where no process sweep sees it, and on Linux outside
// the run's Landlock domain. The git and tool guards' kept hashes catch what
// it writes to watched files once it has written; this guard keeps a
// trusted run from starting while it still can.
//
// Containers are told apart by what they can write, never by when they were
// created: the engine is shared by every box of the user, and a sibling
// box's trusted build (a database for its tests) is no reason to refuse.
package containerguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// DefaultTimeout bounds one check: a listing and an inspection per running
// container, against a local engine.
const DefaultTimeout = 30 * time.Second

// Guard implements ports.ContainerGuard.
type Guard struct {
	// Runner runs the docker CLI, with the box's environment: the engine
	// its runs reach (DOCKER_HOST, or the current context).
	Runner execx.Runner
	// Paths are what the box's guards watch besides the clone: the user's
	// git configuration, the directories on PATH, kiln's records. Asked at
	// every check: an include can name another file since.
	Paths func() []string
	// Host is the engine the box's unit declares (DOCKER_HOST), or empty.
	Host string
	// Timeout bounds one check. Zero means DefaultTimeout.
	Timeout time.Duration
}

// container is what docker inspect says of one container.
type container struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Mounts []struct {
		Type        string `json:"Type"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
}

// Clean implements ports.ContainerGuard.
//
// No docker CLI, or no engine where the CLI looks when the box declares
// none, has no container to refuse for. Anything else kiln cannot read
// refuses, a declared engine that cannot be reached included: a container
// it cannot see into is one it cannot clear.
func (g *Guard) Clean(ctx context.Context, repoDir string) error {
	if _, err := g.Runner.LookPath("docker"); err != nil {
		return nil
	}
	// Bounded by the guard, not by the build's budget: the check is not the
	// build, and a budget that ran out while it asked must not read as a
	// container found. Its own timeout refuses, as any unread engine does.
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	res, err := g.Runner.Run(ctx, execx.Cmd{Name: "docker", Args: []string{"ps", "--no-trunc", "--quiet"}})
	if err != nil {
		if engineDown(err) {
			if g.Host == "" {
				return nil
			}
			// The box declares its engine, and a run can unlink its socket:
			// the containers keep running, unseen.
			return fmt.Errorf("%w: the box's docker engine (DOCKER_HOST=%s) cannot be reached, so kiln cannot "+
				"rule out a container a run left there; start it, or check what removed its socket: %w",
				ports.ErrContainerRunning, g.Host, err)
		}
		return fmt.Errorf("%w: kiln cannot list the running containers to rule one out: %w", ports.ErrContainerRunning, err)
	}
	var watched []string
	if g.Paths != nil {
		watched = slices.Clone(g.Paths())
	}
	watched = append(watched, repoDir)
	var found []string
	for id := range strings.FieldsSeq(res.Stdout) {
		c, gone, err := g.inspect(ctx, id)
		if gone {
			continue
		}
		if err != nil {
			return fmt.Errorf("%w: kiln cannot read container %s's mounts to rule it out: %w", ports.ErrContainerRunning, id, err)
		}
		found = append(found, c.reaching(watched)...)
	}
	if len(found) > 0 {
		return fmt.Errorf("%w: %s. A run without secrets can start a container detached on the box's "+
			"docker engine, where no sweep stops it (#262). Trusted runs start once it is gone: "+
			"review it, then docker rm -f it", ports.ErrContainerRunning, strings.Join(found, "; "))
	}
	return nil
}

// inspect reads one container. gone is true when it stopped and was removed
// since the listing.
func (g *Guard) inspect(ctx context.Context, id string) (c container, gone bool, err error) {
	res, err := g.Runner.Run(ctx, execx.Cmd{Name: "docker", Args: []string{"inspect", "--type", "container", id}})
	if err != nil {
		var exit *execx.ExitError
		if errors.As(err, &exit) && strings.Contains(strings.ToLower(exit.Stderr), "no such container") {
			return c, true, nil
		}
		return c, false, err
	}
	var all []container
	if err := json.Unmarshal([]byte(res.Stdout), &all); err != nil {
		return c, false, err
	}
	if len(all) != 1 {
		return c, false, fmt.Errorf("docker inspect returned %d containers for one id", len(all))
	}
	return all[0], false, nil
}

// reaching describes each writable mount of c that reaches a watched path:
// the path itself, a directory above it, or one inside it.
func (c container) reaching(watched []string) []string {
	var out []string
	name := strings.TrimPrefix(c.Name, "/")
	if name == "" {
		name = c.ID
	}
	for _, m := range c.Mounts {
		if !m.RW || m.Source == "" {
			continue
		}
		for _, w := range watched {
			if overlaps(m.Source, w) {
				out = append(out, fmt.Sprintf("container %s (%s) mounts %s writable at %s, which reaches %s",
					name, short(c.ID), m.Source, m.Destination, w))
				break
			}
		}
	}
	return out
}

// overlaps reports whether one of a and b contains the other, compared as
// given and where each resolves.
func overlaps(a, b string) bool {
	for _, x := range forms(a) {
		for _, y := range forms(b) {
			if within(x, y) || within(y, x) {
				return true
			}
		}
	}
	return false
}

// forms are p cleaned, and where it resolves when it exists: macOS names
// /private/var as /var, and a box's directory can be a link.
func forms(p string) []string {
	p = filepath.Clean(p)
	out := []string{p}
	if real, err := resolve(p); err == nil && real != p {
		out = append(out, real)
	}
	return out
}

// resolve is p with symlinks resolved, through its nearest existing parent
// when p itself does not exist yet (a record directory not yet created).
func resolve(p string) (string, error) {
	rest := ""
	for {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(real, rest), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", os.ErrNotExist
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// within reports whether p is dir or inside it.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// engineDown reports a docker CLI that reached no engine, in either
// wording it has used.
func engineDown(err error) bool {
	var exit *execx.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	return strings.Contains(exit.Stderr, "Cannot connect to the Docker daemon") ||
		strings.Contains(exit.Stderr, "failed to connect to the docker API")
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
