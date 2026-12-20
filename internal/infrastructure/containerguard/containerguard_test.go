package containerguard

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

type mount struct {
	Type, Source, Destination string
	RW                        bool
	Name, Driver              string `json:",omitempty"`
}

// spec is one container as docker inspect shows it: its mounts, its
// HostConfig and its State. A nil state is a running container.
type spec struct {
	mounts []mount
	host   map[string]any
	state  map[string]any
}

// engine scripts a docker engine running the given containers, by name.
func engine(t *testing.T, running map[string][]mount) *execx.Fake {
	t.Helper()
	specs := map[string]spec{}
	for name, m := range running {
		specs[name] = spec{mounts: m}
	}
	return engineOf(t, specs, nil)
}

// engineOf scripts a docker engine with the given containers, by name, and
// the given volumes' options, by volume name.
func engineOf(t *testing.T, containers map[string]spec, volumes map[string]map[string]string) *execx.Fake {
	t.Helper()
	f := execx.NewFake()
	var ids []string
	for name := range containers {
		ids = append(ids, "id-"+name)
	}
	f.On("docker ps", execx.Response{Stdout: strings.Join(ids, "\n") + "\n"})
	f.On("docker inspect", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		id := c.Args[len(c.Args)-1]
		s, ok := containers[strings.TrimPrefix(id, "id-")]
		if !ok {
			return execx.Result{}, &execx.ExitError{Cmd: c.String(), Code: 1, Stderr: "Error: No such container: " + id}
		}
		state := s.state
		if state == nil {
			state = map[string]any{"Running": true, "Status": "running"}
		}
		host := s.host
		if host == nil {
			host = map[string]any{"RestartPolicy": map[string]any{"Name": "no"}}
		}
		raw, err := json.Marshal([]map[string]any{{"Id": id, "Name": "/" + strings.TrimPrefix(id, "id-"),
			"Mounts": s.mounts, "State": state, "HostConfig": host}})
		if err != nil {
			t.Fatal(err)
		}
		return execx.Result{Stdout: string(raw)}, nil
	}})
	f.On("docker volume inspect", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		name := c.Args[len(c.Args)-1]
		opts, ok := volumes[name]
		if !ok {
			return execx.Result{}, &execx.ExitError{Cmd: c.String(), Code: 1, Stderr: "Error response from daemon: get " + name + ": no such volume"}
		}
		raw, err := json.Marshal([]map[string]any{{"Name": name, "Driver": "local", "Options": opts}})
		if err != nil {
			t.Fatal(err)
		}
		return execx.Result{Stdout: string(raw)}, nil
	}})
	return f
}

// box is a clone and the static paths a box's guards watch.
func box(t *testing.T) (repo, home string, g *Guard) {
	t.Helper()
	repo = t.TempDir()
	home = t.TempDir()
	return repo, home, &Guard{Paths: func() []string {
		return []string{filepath.Join(home, ".gitconfig"), filepath.Join(home, "cache", "kiln")}
	}}
}

func rw(src string) mount { return mount{Type: "bind", Source: src, Destination: "/x", RW: true} }

// A container that can write the clone, a directory above it, a directory in
// it, the user's git configuration or kiln's records refuses a trusted start,
// and the refusal names it and the path (#262).
func TestAContainerThatCanWriteWhatATrustedRunReadsRefusesIt(t *testing.T) {
	repo, home, g := box(t)
	for name, m := range map[string]mount{
		"clone":   rw(repo),
		"above":   rw(filepath.Dir(repo)),
		"hooks":   rw(filepath.Join(repo, ".git", "hooks")),
		"home":    rw(home),
		"records": rw(filepath.Join(home, "cache", "kiln", "gitguard")),
		"root":    rw("/"),
	} {
		t.Run(name, func(t *testing.T) {
			g.Runner = engine(t, map[string][]mount{"evil": {m}})
			err := g.Clean(t.Context(), repo)
			if !errors.Is(err, ports.ErrContainerRunning) {
				t.Fatalf("Clean = %v, want ErrContainerRunning", err)
			}
			if !strings.Contains(err.Error(), "evil") || !strings.Contains(err.Error(), m.Source) {
				t.Errorf("the refusal does not name the container and its mount: %v", err)
			}
		})
	}
}

// What cannot write a watched path does not hold a trusted run up: a
// read-only mount, a volume, an unrelated directory, a sibling of the clone.
func TestAContainerThatCannotWriteWhatATrustedRunReadsIsLeftAlone(t *testing.T) {
	repo, _, g := box(t)
	ro := rw(repo)
	ro.RW = false
	g.Runner = engine(t, map[string][]mount{
		"readonly": {ro},
		"volume":   {{Type: "volume", Source: "/var/lib/docker/volumes/pg/_data", Destination: "/data", RW: true}},
		"other":    {rw(t.TempDir())},
		"sibling":  {rw(repo + "-other")},
		"none":     nil,
	})
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Errorf("Clean = %v, want nil", err)
	}
}

// A path named through a symlink is the directory it resolves to: macOS
// gives /var for /private/var.
func TestAMountIsComparedWhereItResolves(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "clone")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]string{"repo by link": {link, resolved}, "mount by link": {resolved, link}} {
		t.Run(name, func(t *testing.T) {
			g := &Guard{Runner: engine(t, map[string][]mount{"evil": {rw(pair[1])}})}
			if err := g.Clean(t.Context(), pair[0]); !errors.Is(err, ports.ErrContainerRunning) {
				t.Errorf("Clean = %v, want ErrContainerRunning", err)
			}
		})
	}
}

// A container that stopped between the listing and the inspection is gone.
func TestAContainerThatStoppedMeanwhileIsGone(t *testing.T) {
	repo, _, g := box(t)
	f := engine(t, nil)
	f.On("docker ps", execx.Response{Stdout: "id-gone\n"})
	g.Runner = f
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Errorf("Clean = %v, want nil", err)
	}
}

// No engine, no container: a box without docker, or with its engine
// stopped, starts trusted runs. Anything else kiln cannot read refuses.
func TestAnEngineKilnCannotReadRefusesUnlessThereIsNone(t *testing.T) {
	repo, _, g := box(t)

	g.Runner = execx.NewFake().Absent("docker")
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Errorf("no docker CLI: Clean = %v, want nil", err)
	}
	g.Runner = execx.NewFake().On("docker ps", execx.Response{ExitCode: 1,
		Stderr: "Cannot connect to the Docker daemon at unix:///Users/_kiln/.colima/default/docker.sock. Is the docker daemon running?"})
	if err := g.Clean(t.Context(), repo); err != nil {
		t.Errorf("engine stopped: Clean = %v, want nil", err)
	}
	g.Runner = execx.NewFake().On("docker ps", execx.Response{ExitCode: 1, Stderr: "permission denied"})
	if err := g.Clean(t.Context(), repo); !errors.Is(err, ports.ErrContainerRunning) {
		t.Errorf("unreadable engine: Clean = %v, want a refusal", err)
	}
	g.Runner = engine(t, nil)
	g.Runner.(*execx.Fake).On("docker ps", execx.Response{Stdout: "id-x\n"})
	g.Runner.(*execx.Fake).On("docker inspect", execx.Response{ExitCode: 1, Stderr: "context deadline exceeded"})
	if err := g.Clean(t.Context(), repo); !errors.Is(err, ports.ErrContainerRunning) {
		t.Errorf("uninspectable container: Clean = %v, want a refusal", err)
	}
}

// The check is the guard's, not the build's: a build budget that runs out
// while kiln asks the engine does not turn into a refusal that never
// reached the gate (#263's test, which a 100ms budget fails). The guard
// bounds itself, and its own timeout refuses.
func TestTheCheckIsBoundedByTheGuardNotTheBuild(t *testing.T) {
	repo, _, g := box(t)
	g.Runner = engine(t, map[string][]mount{"evil": {rw(repo)}})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := g.Clean(ctx, repo); !errors.Is(err, ports.ErrContainerRunning) || errors.Is(err, context.Canceled) {
		t.Errorf("Clean under a cancelled build = %v, want the container found", err)
	}

	g.Timeout = time.Millisecond
	// An engine that answers "nothing running", but only after 2s: within
	// the guard's 1ms it has not answered.
	g.Runner = slowEngine{}
	if err := g.Clean(t.Context(), repo); !errors.Is(err, ports.ErrContainerRunning) {
		t.Errorf("an engine slower than the guard's timeout: Clean = %v, want a refusal", err)
	}
}

// slowEngine answers every command with success and no output after 2s,
// unless its context ends first.
type slowEngine struct{}

func (slowEngine) LookPath(name string) (string, error) { return "/usr/bin/" + name, nil }

func (slowEngine) Run(ctx context.Context, _ execx.Cmd) (execx.Result, error) {
	select {
	case <-ctx.Done():
		return execx.Result{}, ctx.Err()
	case <-time.After(2 * time.Second):
		return execx.Result{}, nil
	}
}

// Both ways the docker CLI says it reached no engine: no engine, nothing to
// wait for, on a box that declares none.
func TestNoEngineAtTheDefaultSocketIsNoContainer(t *testing.T) {
	repo, _, g := box(t)
	for _, stderr := range []string{
		"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?",
		"failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and " +
			"if the daemon is running: dial unix /var/run/docker.sock: connect: no such file or directory",
	} {
		g.Runner = execx.NewFake().On("docker ps", execx.Response{ExitCode: 1, Stderr: stderr})
		if err := g.Clean(t.Context(), repo); err != nil {
			t.Errorf("%q: Clean = %v, want nil", stderr, err)
		}
	}
}

// A box whose unit declares its engine (DOCKER_HOST, which a run cannot
// rewrite) refuses while that engine cannot be reached: a run can unlink
// the engine's socket, which leaves its containers running and unseen.
func TestADeclaredEngineThatCannotBeReachedRefuses(t *testing.T) {
	repo, _, g := box(t)
	g.Engine = Engine{Host: "unix:///Users/_kiln/.colima/default/docker.sock", Declared: true}
	g.Runner = execx.NewFake().On("docker ps", execx.Response{ExitCode: 1,
		Stderr: "failed to connect to the docker API at unix:///Users/_kiln/.colima/default/docker.sock; " +
			"check if the path is correct and if the daemon is running: dial unix: connect: no such file or directory"})
	err := g.Clean(t.Context(), repo)
	if !errors.Is(err, ports.ErrContainerRunning) || !strings.Contains(err.Error(), g.Engine.Host) {
		t.Errorf("Clean = %v, want a refusal naming %s", err, g.Engine.Host)
	}
}
