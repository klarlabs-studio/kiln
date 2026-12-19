package containerguard

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// A container that reaches the host without a bind mount of a watched path
// refuses a trusted start too (#268 review): privileged, in the host's pid
// namespace, with capabilities or devices added, or with the engine's
// socket mounted, read-only or not. On colima and Lima the engine's VM
// mounts /Users, so nsenter or a sibling container started through the
// socket reaches the clone.
func TestAContainerThatCanReachTheHostRefuses(t *testing.T) {
	repo, _, g := box(t)
	g.Engine = Engine{Host: "unix:///Users/_kiln/.colima/default/docker.sock", Declared: true}
	restartNo := map[string]any{"Name": "no"}
	ro := func(src string) mount { return mount{Type: "bind", Source: src, Destination: "/s"} }
	for name, c := range map[string]struct {
		s    spec
		says string
	}{
		"privileged":    {spec{host: map[string]any{"Privileged": true, "RestartPolicy": restartNo}}, "privileged"},
		"host pid":      {spec{host: map[string]any{"PidMode": "host", "RestartPolicy": restartNo}}, "pid"},
		"caps":          {spec{host: map[string]any{"CapAdd": []string{"SYS_ADMIN"}, "RestartPolicy": restartNo}}, "SYS_ADMIN"},
		"devices":       {spec{host: map[string]any{"Devices": []map[string]string{{"PathOnHost": "/dev/fuse"}}, "RestartPolicy": restartNo}}, "/dev/fuse"},
		"socket":        {spec{mounts: []mount{ro("/var/run/docker.sock")}}, "/var/run/docker.sock"},
		"run socket":    {spec{mounts: []mount{ro("/run/docker.sock")}}, "/run/docker.sock"},
		"socket's dir":  {spec{mounts: []mount{ro("/var/run")}}, "/var/run"},
		"pinned socket": {spec{mounts: []mount{ro("/Users/_kiln/.colima/default/docker.sock")}}, ".colima"},
		"root":          {spec{mounts: []mount{ro("/")}}, "socket"},
	} {
		t.Run(name, func(t *testing.T) {
			g.Runner = engineOf(t, map[string]spec{"evil": c.s}, nil)
			err := g.Clean(t.Context(), repo)
			if !errors.Is(err, ports.ErrContainerRunning) {
				t.Fatalf("Clean = %v, want ErrContainerRunning", err)
			}
			if !strings.Contains(err.Error(), "evil") || !strings.Contains(err.Error(), c.says) {
				t.Errorf("the refusal does not name the container and %q: %v", c.says, err)
			}
		})
	}
}

// A named volume of the local driver made with o=bind and device=<path> is
// a bind mount of that path: it counts where it lands (#268 review).
func TestABindBackedVolumeCountsAsItsDevice(t *testing.T) {
	repo, home, g := box(t)
	vol := func(name string, rw bool) mount {
		return mount{Type: "volume", Name: name, Driver: "local", Source: "/var/lib/docker/volumes/" + name + "/_data", Destination: "/v", RW: rw}
	}
	volumes := map[string]map[string]string{
		"clone":     {"type": "none", "o": "bind", "device": repo},
		"records":   {"type": "none", "o": "rbind", "device": filepath.Join(home, "cache")},
		"readonly":  {"type": "none", "o": "bind,ro", "device": repo},
		"elsewhere": {"type": "none", "o": "bind", "device": t.TempDir()},
		"plain":     {},
	}
	for name, want := range map[string]bool{"clone": true, "records": true, "readonly": false, "elsewhere": false, "plain": false} {
		t.Run(name, func(t *testing.T) {
			g.Runner = engineOf(t, map[string]spec{"evil": {mounts: []mount{vol(name, true)}}}, volumes)
			err := g.Clean(t.Context(), repo)
			if got := errors.Is(err, ports.ErrContainerRunning); got != want {
				t.Fatalf("Clean = %v, want a refusal: %v", err, want)
			}
			if want && (!strings.Contains(err.Error(), "volume "+name) || !strings.Contains(err.Error(), volumes[name]["device"])) {
				t.Errorf("the refusal does not name the volume and its device: %v", err)
			}
		})
	}
	t.Run("mounted read-only", func(t *testing.T) {
		g.Runner = engineOf(t, map[string]spec{"evil": {mounts: []mount{vol("clone", false)}}}, volumes)
		if err := g.Clean(t.Context(), repo); err != nil {
			t.Errorf("Clean = %v, want nil", err)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		g.Runner = engineOf(t, map[string]spec{"evil": {mounts: []mount{vol("gone", true)}}}, volumes)
		if err := g.Clean(t.Context(), repo); !errors.Is(err, ports.ErrContainerRunning) {
			t.Errorf("a volume kiln cannot read: Clean = %v, want a refusal", err)
		}
	})
}

// A stopped container the engine can start again (any restart policy but
// no) counts: it can be running before the trusted run ends. The listing
// includes stopped containers, and one that cannot restart is gone.
func TestAStoppedContainerThatCanRestartCounts(t *testing.T) {
	repo, _, g := box(t)
	stopped := map[string]any{"Running": false, "Status": "exited"}
	for policy, want := range map[string]bool{"always": true, "unless-stopped": true, "on-failure": true, "no": false, "": false} {
		t.Run("restart "+policy, func(t *testing.T) {
			f := engineOf(t, map[string]spec{"evil": {mounts: []mount{rw(repo)}, state: stopped,
				host: map[string]any{"RestartPolicy": map[string]any{"Name": policy}}}}, nil)
			g.Runner = f
			err := g.Clean(t.Context(), repo)
			if got := errors.Is(err, ports.ErrContainerRunning); got != want {
				t.Fatalf("Clean = %v, want a refusal: %v", err, want)
			}
			if ps := f.Find("docker ps"); ps == nil || !slices.Contains(ps.Args, "-a") {
				t.Errorf("the listing leaves stopped containers out: %v", ps)
			}
		})
	}
	t.Run("restarting", func(t *testing.T) {
		g.Runner = engineOf(t, map[string]spec{"evil": {mounts: []mount{rw(repo)},
			state: map[string]any{"Running": false, "Restarting": true, "Status": "restarting"}}}, nil)
		if err := g.Clean(t.Context(), repo); !errors.Is(err, ports.ErrContainerRunning) {
			t.Errorf("Clean = %v, want a refusal", err)
		}
	})
}

// The guard asks the engine pinned at boot, through a docker configuration
// of its own: a run can rewrite ~/.docker/config.json's currentContext, or
// the unit's environment names a context, and neither moves the check to
// an engine with nothing on it (#268 review).
func TestTheGuardAsksThePinnedEngineWithItsOwnConfig(t *testing.T) {
	repo, _, g := box(t)
	user := []string{"HOME=/Users/_kiln", "PATH=/usr/bin:/bin", "DOCKER_CONTEXT=planted",
		"DOCKER_HOST=unix:///planted.sock", "DOCKER_CONFIG=/Users/_kiln/.docker"}
	g.Environ = func() []string { return user }
	for name, e := range map[string]Engine{
		"pinned":  {Host: "unix:///Users/_kiln/.colima/default/docker.sock", Declared: true},
		"default": {Host: "unix:///var/run/docker.sock"},
		"none":    {},
	} {
		t.Run(name, func(t *testing.T) {
			g.Engine = e
			var configs []string
			f := engine(t, map[string][]mount{"db": nil})
			inspect := f.Responses["docker inspect"].Fn
			f.On("docker inspect", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
				if entries, err := os.ReadDir(value(c.Env, "DOCKER_CONFIG")); err != nil || len(entries) != 0 {
					t.Errorf("docker ran with a configuration that is not kiln's own, empty: %v %v", entries, err)
				}
				return inspect(c)
			}})
			g.Runner = f
			if err := g.Clean(t.Context(), repo); err != nil {
				t.Fatalf("Clean = %v", err)
			}
			for _, c := range f.Calls() {
				if c.Env == nil {
					t.Fatalf("%s ran with the user's environment", c)
				}
				cfg := value(c.Env, "DOCKER_CONFIG")
				configs = append(configs, cfg)
				if cfg == "" || cfg == "/Users/_kiln/.docker" || !filepath.IsAbs(cfg) {
					t.Errorf("%s: DOCKER_CONFIG = %q, want a directory of kiln's own", c, cfg)
				}
				if has(c.Env, "DOCKER_CONTEXT") {
					t.Errorf("%s: the environment names a context: %q", c, c.Env)
				}
				if got := value(c.Env, "DOCKER_HOST"); got != e.Host || (e.Host == "" && has(c.Env, "DOCKER_HOST")) {
					t.Errorf("%s: DOCKER_HOST = %q, want the pinned %q", c, got, e.Host)
				}
				if value(c.Env, "PATH") != "/usr/bin:/bin" {
					t.Errorf("%s: the rest of the environment was not kept: %q", c, c.Env)
				}
			}
			if len(configs) < 2 {
				t.Fatalf("calls: %v", f.Lines())
			}
			if _, err := os.Stat(configs[0]); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("kiln's docker configuration %s outlived the check: %v", configs[0], err)
			}
		})
	}
}

// An engine kiln could not pin at boot refuses, saying why: it cannot tell
// which engine a run reached.
func TestAnEngineKilnCouldNotPinRefuses(t *testing.T) {
	repo, _, g := box(t)
	g.Engine = Engine{Unresolved: "docker context inspect: exit 1: unreadable config.json"}
	g.Runner = engine(t, nil)
	err := g.Clean(t.Context(), repo)
	if !errors.Is(err, ports.ErrContainerRunning) || !strings.Contains(err.Error(), "unreadable config.json") {
		t.Errorf("Clean = %v, want a refusal that says why the engine was not pinned", err)
	}
}

func value(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

func has(env []string, key string) bool {
	return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, key+"=") })
}
