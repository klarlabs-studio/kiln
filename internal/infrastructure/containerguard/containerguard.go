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
// What can write is more than a writable bind mount: a bind-backed volume,
// the engine's socket (a container started through it mounts anything), and
// a privileged, host-pid, capability- or device-adding container, which on
// colima and Lima reaches /Users through the VM. A stopped container the
// engine restarts counts as running.
//
// The engine asked is the one `kiln box install` pinned into the unit
// (Resolve, then Pinned at boot), through a docker configuration of kiln's
// own: the box user's config.json, which a run can rewrite, never chooses
// it.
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
	// Runner runs the docker CLI. The check gives it an environment of its
	// own: Engine's host and a docker configuration only kiln wrote.
	Runner execx.Runner
	// Paths are what the box's guards watch besides the clone: the user's
	// git configuration, the directories on PATH, kiln's records. Asked at
	// every check: an include can name another file since.
	Paths func() []string
	// Engine is the engine the unit pins (Pinned).
	Engine Engine
	// Environ is the environment the docker CLI starts from, before the
	// check replaces what selects an engine. Nil means os.Environ.
	Environ func() []string
	// Timeout bounds one check. Zero means DefaultTimeout.
	Timeout time.Duration
}

// container is what docker inspect says of one container.
type container struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Driver      string `json:"Driver"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
	State struct {
		Running    bool `json:"Running"`
		Restarting bool `json:"Restarting"`
	} `json:"State"`
	HostConfig struct {
		Privileged bool     `json:"Privileged"`
		PidMode    string   `json:"PidMode"`
		CapAdd     []string `json:"CapAdd"`
		Devices    []struct {
			PathOnHost string `json:"PathOnHost"`
		} `json:"Devices"`
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
}

// live reports whether c runs, or can run again before a trusted run ends:
// the engine restarts a container under any restart policy but no.
func (c container) live() bool {
	if c.State.Running || c.State.Restarting {
		return true
	}
	p := c.HostConfig.RestartPolicy.Name
	return p != "" && p != "no"
}

// Clean implements ports.ContainerGuard.
//
// No docker CLI, or no engine at the default endpoint of a box that chose
// none, has no container to refuse for. Anything else kiln cannot read
// refuses, the box's own engine being down included: a container it cannot
// see into is one it cannot clear.
func (g *Guard) Clean(ctx context.Context, repoDir string) error {
	if g.Engine.Unresolved != "" {
		return fmt.Errorf("%w: kiln could not pin the box's docker engine when it started (%s), so it cannot tell "+
			"which engine a run reached; fix docker's configuration, then restart the box", ports.ErrContainerRunning, g.Engine.Unresolved)
	}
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
	// A docker configuration of kiln's own, empty: the user's names the
	// current context, and a run can rewrite it.
	cfg, err := os.MkdirTemp("", "kiln-docker-")
	if err != nil {
		return fmt.Errorf("%w: kiln cannot make its own docker configuration: %w", ports.ErrContainerRunning, err)
	}
	defer func() { _ = os.RemoveAll(cfg) }()
	k := &check{g: g, ctx: ctx, env: g.environ(cfg), volumes: map[string]volume{}}

	// Stopped containers too: one the engine restarts can run again before
	// the trusted run ends.
	res, err := k.docker("ps", "-a", "--no-trunc", "--quiet")
	if err != nil {
		if engineDown(err) {
			if !g.Engine.Declared {
				return nil
			}
			// The box chose its engine, and a run can unlink its socket:
			// the containers keep running, unseen.
			return fmt.Errorf("%w: the box's docker engine (%s) cannot be reached, so kiln cannot "+
				"rule out a container a run left there; start it, or check what removed its socket: %w",
				ports.ErrContainerRunning, g.Engine.Host, err)
		}
		return fmt.Errorf("%w: kiln cannot list the containers to rule one out: %w", ports.ErrContainerRunning, err)
	}
	if g.Paths != nil {
		k.watched = slices.Clone(g.Paths())
	}
	k.watched = append(k.watched, repoDir)
	k.sockets = engineSockets(g.Engine.Host)
	var found []string
	for id := range strings.FieldsSeq(res.Stdout) {
		c, gone, err := k.inspect(id)
		if gone {
			continue
		}
		if err != nil {
			return fmt.Errorf("%w: kiln cannot read container %s to rule it out: %w", ports.ErrContainerRunning, id, err)
		}
		if !c.live() {
			continue
		}
		reach, err := k.reaching(c)
		if err != nil {
			return fmt.Errorf("%w: kiln cannot read container %s's mounts to rule it out: %w", ports.ErrContainerRunning, id, err)
		}
		found = append(found, reach...)
	}
	if len(found) > 0 {
		return fmt.Errorf("%w: %s. A run without secrets can start a container detached on the box's "+
			"docker engine, where no sweep stops it (#262). Trusted runs start once it is gone: "+
			"review it, then docker rm -f it", ports.ErrContainerRunning, strings.Join(found, "; "))
	}
	return nil
}

// environ is the docker CLI's environment for one check: the box's, with
// what selects an engine replaced by the pinned engine and cfg.
func (g *Guard) environ(cfg string) []string {
	base := os.Environ
	if g.Environ != nil {
		base = g.Environ
	}
	var env []string
	for _, kv := range base() {
		key, _, _ := strings.Cut(kv, "=")
		switch key {
		case "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG":
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "DOCKER_CONFIG="+cfg)
	if g.Engine.Host != "" {
		env = append(env, "DOCKER_HOST="+g.Engine.Host)
	}
	return env
}

// engineSockets are where an engine's socket is found: the pinned
// endpoint's, and the paths the engine's VM (colima, Lima, Docker Desktop)
// or a Linux host serve it at.
func engineSockets(host string) []string {
	out := []string{"/var/run/docker.sock", "/run/docker.sock"}
	if p, ok := strings.CutPrefix(host, "unix://"); ok && p != "" {
		out = append(out, p)
	}
	return out
}

// check is one Clean: the engine's answers, read once.
type check struct {
	g       *Guard
	ctx     context.Context
	env     []string
	watched []string
	sockets []string
	volumes map[string]volume
}

func (k *check) docker(args ...string) (execx.Result, error) {
	return k.g.Runner.Run(k.ctx, execx.Cmd{Name: "docker", Args: args, Env: k.env})
}

// inspect reads one container. gone is true when it was removed since the
// listing.
func (k *check) inspect(id string) (c container, gone bool, err error) {
	res, err := k.docker("inspect", "--type", "container", id)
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

// volume is where a local volume made with o=bind lands on the engine's
// host: device, read-only when its options say ro.
type volume struct {
	device string
	ro     bool
}

// volume reads a named volume of the local driver, once per check.
func (k *check) volume(name string) (volume, error) {
	if v, ok := k.volumes[name]; ok {
		return v, nil
	}
	res, err := k.docker("volume", "inspect", name)
	if err != nil {
		return volume{}, err
	}
	var all []struct {
		Options map[string]string `json:"Options"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &all); err != nil {
		return volume{}, err
	}
	if len(all) != 1 {
		return volume{}, fmt.Errorf("docker volume inspect returned %d volumes for one name", len(all))
	}
	var v volume
	var bind bool
	for o := range strings.SplitSeq(all[0].Options["o"], ",") {
		switch strings.TrimSpace(o) {
		case "bind", "rbind":
			bind = true
		case "ro":
			v.ro = true
		}
	}
	if bind {
		v.device = all[0].Options["device"]
	}
	k.volumes[name] = v
	return v, nil
}

// reaching describes how c reaches the host past its own filesystem: run
// privileged or in the host's pid namespace, with capabilities or devices
// added, with the engine's socket mounted (read-only too: connect(2) needs
// no write), or with a watched path mounted writable, directly or through
// a bind-backed volume.
func (k *check) reaching(c container) ([]string, error) {
	name := strings.TrimPrefix(c.Name, "/")
	if name == "" {
		name = c.ID
	}
	who := fmt.Sprintf("container %s (%s)", name, short(c.ID))
	var out []string
	h := c.HostConfig
	if h.Privileged {
		out = append(out, who+" runs privileged")
	}
	if h.PidMode == "host" {
		out = append(out, who+" shares the host's pid namespace")
	}
	if len(h.CapAdd) > 0 {
		out = append(out, fmt.Sprintf("%s adds capabilities %s", who, strings.Join(h.CapAdd, ",")))
	}
	if len(h.Devices) > 0 {
		var devs []string
		for _, d := range h.Devices {
			devs = append(devs, d.PathOnHost)
		}
		out = append(out, fmt.Sprintf("%s maps devices %s", who, strings.Join(devs, ",")))
	}
	for _, m := range c.Mounts {
		src, rw, what := m.Source, m.RW, m.Source
		if m.Type == "volume" && m.Name != "" && (m.Driver == "local" || m.Driver == "") {
			v, err := k.volume(m.Name)
			if err != nil {
				return nil, fmt.Errorf("volume %s: %w", m.Name, err)
			}
			if v.device != "" {
				src, rw, what = v.device, rw && !v.ro, fmt.Sprintf("volume %s (bound to %s)", m.Name, v.device)
			}
		}
		if src == "" {
			continue
		}
		if sock := k.socketUnder(src); sock != "" {
			out = append(out, fmt.Sprintf("%s mounts %s at %s, which holds the engine's socket %s", who, what, m.Destination, sock))
			continue
		}
		if !rw {
			continue
		}
		for _, w := range k.watched {
			if overlaps(src, w) {
				out = append(out, fmt.Sprintf("%s mounts %s writable at %s, which reaches %s", who, what, m.Destination, w))
				break
			}
		}
	}
	return out, nil
}

// socketUnder is the engine socket src is or holds, or "".
func (k *check) socketUnder(src string) string {
	for _, sock := range k.sockets {
		for _, x := range forms(sock) {
			for _, y := range forms(src) {
				if within(x, y) {
					return sock
				}
			}
		}
	}
	return ""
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

// EngineDown reports a docker CLI that reached no engine: for another
// caller that, like the guard, has nothing to look at then.
func EngineDown(err error) bool { return engineDown(err) }

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
