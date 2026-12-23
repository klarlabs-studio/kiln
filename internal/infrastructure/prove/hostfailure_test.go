package prove

import (
	"errors"
	"io"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// wardenSays is a warden that prints out, as a gate step would, and exits 1.
func wardenSays(out string) *execx.Fake {
	return fakeRepo().On("warden run pre-push", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		if c.Stderr != nil {
			_, _ = io.WriteString(c.Stderr, out)
		}
		return execx.Result{ExitCode: 1}, &execx.ExitError{Cmd: c.String(), Code: 1}
	}})
}

// A gate that failed because the host did — the container runtime's disk
// read-only, the disk full, the docker daemon gone — has not judged the
// commit (#298). The failure says the host failed, and still wraps the
// gate's own failure.
func TestAGateTheHostFailedIsInconclusive(t *testing.T) {
	for name, out := range map[string]string{
		"docker's VM filesystem read-only": "==> linux-test\nError response from daemon: error creating temporary lease: write " +
			"/var/lib/desktop-containerd/daemon/io.containerd.metadata.v1.bolt/meta.db: read-only file system\n",
		"the disk full":          "go: writing build cache: write /tmp/go-build123/x: no space left on device\n",
		"the docker daemon gone": "docker: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\n",
		// #345: git refused the gate's own worktree under the clone's .git,
		// which the box's confinement keeps read-only: the box's, not the
		// commit's.
		"git refused a worktree under .git": "Preparing worktree (detached HEAD 2dedf38)\n" +
			"fatal: could not create directory of '/srv/box/.git/worktrees/warden-wt-3959522768': Permission denied\n",
	} {
		t.Run(name, func(t *testing.T) {
			err := NewWarden(wardenSays(out), "warden", "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: "/repo", SHA: "abc123", Policy: trusted, Output: io.Discard,
			})
			if !errors.Is(err, ports.ErrHostFailed) {
				t.Fatalf("err = %v, want ports.ErrHostFailed", err)
			}
		})
	}
}

// What only looks like it: a test of the commit's own that hits a
// read-only path (its sandbox, its own fixture) is the commit's failure,
// and so is a rejection that says nothing about the host.
func TestAGateRejectionNamingNoHostFailureStaysTheCommits(t *testing.T) {
	for name, out := range map[string]string{
		"a read-only path of the test's own": "--- FAIL: TestWrite\n    open /repo/testdata/out: read-only file system\n",
		"lint":                               "lint failed\n",
		// A test of the commit's own that cannot write some directory: not
		// git's worktree registry.
		"a directory of the test's own": "--- FAIL: TestCache\n    could not create directory of '/repo/cache': Permission denied\n",
	} {
		t.Run(name, func(t *testing.T) {
			err := NewWarden(wardenSays(out), "warden", "nox").Prove(t.Context(), ports.ProveRequest{
				RepoDir: "/repo", SHA: "abc123", Policy: trusted, Output: io.Discard,
			})
			if errors.Is(err, ports.ErrHostFailed) || !errors.Is(err, ports.ErrGateFailed) {
				t.Fatalf("err = %v, want a plain gate failure", err)
			}
		})
	}
}

// wardenSaysInParts is wardenSays writing its output in separate writes.
func wardenSaysInParts(parts ...string) *execx.Fake {
	return fakeRepo().On("warden run pre-push", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		for _, p := range parts {
			if c.Stderr != nil {
				_, _ = io.WriteString(c.Stderr, p)
			}
		}
		return execx.Result{ExitCode: 1}, &execx.ExitError{Cmd: c.String(), Code: 1}
	}})
}
