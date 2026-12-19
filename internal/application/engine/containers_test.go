package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

type containers struct {
	err  error
	dirs []string
}

func (c *containers) Clean(_ context.Context, dir string) error {
	c.dirs = append(c.dirs, dir)
	return c.err
}

// A detached container an untrusted run started on the box's docker engine
// is out of every process sweep's reach (#262). While one can still write
// what a trusted run reads, the trusted run does not start.
func TestATrustedRunRefusesWhileAContainerCanWriteTheBox(t *testing.T) {
	h := newHarness(t)
	c := &containers{err: fmt.Errorf("%w: evil mounts the clone", ports.ErrContainerRunning)}
	h.engine.Containers = c

	r := req(t, isolation.EventPush, false, "refs/heads/main")
	_, err := h.engine.Execute(t.Context(), r)

	if !errors.Is(err, ports.ErrContainerRunning) || h.proved != 0 {
		t.Fatalf("err = %v, proved = %d: a trusted run started beside a container that writes the box", err, h.proved)
	}
	if len(c.dirs) != 1 || c.dirs[0] != r.Dir {
		t.Errorf("checked %q, want the box's directory %q once", c.dirs, r.Dir)
	}
}

// A run without secrets has nothing a container could reach: it is not
// held up by one.
func TestAnUntrustedRunIsNotHeldUpByContainers(t *testing.T) {
	h := newHarness(t)
	c := &containers{err: ports.ErrContainerRunning}
	h.engine.Containers = c

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/1/head")); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(c.dirs) != 0 {
		t.Errorf("an untrusted run checked the containers: %q", c.dirs)
	}
}

// The tool guard goes before the container guard: the docker binary the
// container guard runs is one the tool guard verified (#268 review).
func TestTheToolsAreVerifiedBeforeDockerRuns(t *testing.T) {
	h := newHarness(t)
	c := &containers{}
	h.engine.Containers = c
	h.engine.ToolGuard = &tools{verifyErr: errPlanted}

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"))
	if !errors.Is(err, errPlanted) {
		t.Fatalf("err = %v, want the tool guard's refusal", err)
	}
	if len(c.dirs) != 0 {
		t.Errorf("the container guard ran docker before the tools were verified: %q", c.dirs)
	}
}
