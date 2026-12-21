package prove

import (
	"errors"
	"io"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// wardenExits is a warden that prints out on stdout or stderr and exits
// code, its ExitError carrying out as its stderr the way a real one does.
func wardenExits(code int, out string, stdout bool) *execx.Fake {
	return fakeRepo().On("warden run pre-push", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		w := c.Stderr
		if stdout {
			w = c.Stdout
		}
		if w != nil {
			_, _ = io.WriteString(w, out)
		}
		return execx.Result{ExitCode: code}, &execx.ExitError{Cmd: c.String(), Code: code, Stderr: out}
	}})
}

func proveWith(t *testing.T, f *execx.Fake) error {
	t.Helper()
	return NewWarden(f, "warden", "nox").Prove(t.Context(), ports.ProveRequest{
		RepoDir: "/repo", SHA: "abc123", Policy: trusted, Output: io.Discard,
	})
}

// The line that names a host failure is the gate's own output, and output
// can carry a secret: a registry URL with its token (#56). Neither the run
// ledger nor the check may keep it: the failure names a fixed cause.
func TestAHostFailureKeepsNoOutputLineInTheLedgerOrTheCheck(t *testing.T) {
	const secret = "SECRETTOKEN"
	for name, tt := range map[string]struct{ out, cause string }{
		"read-only": {"Error response from daemon: push https://bot:" + secret + "@registry.example/v2/x: read-only file system\n",
			"the container runtime's disk was read-only"},
		"disk full": {"write https://bot:" + secret + "@cache.example/x: no space left on device\n", "the disk was full"},
		"docker gone": {"Cannot connect to the Docker daemon at tcp://bot:" + secret + "@dockerhost:2376\n",
			"the docker daemon could not be reached"},
	} {
		t.Run(name, func(t *testing.T) {
			err := proveWith(t, wardenExits(1, tt.out, false))
			if !errors.Is(err, ports.ErrHostFailed) {
				t.Fatalf("err = %v, want ErrHostFailed", err)
			}
			r := run.New("abc123", "refs/heads/main", "push", false, "o/r")
			r.Fail(err)
			if strings.Contains(r.Error, secret) {
				t.Errorf("the ledger keeps the gate's output: %q", r.Error)
			}
			if !strings.Contains(r.Error, tt.cause) {
				t.Errorf("the ledger should name the cause %q: %q", tt.cause, r.Error)
			}
			_, title, summary := ports.ProveSummary(false, "", err)
			if strings.Contains(title+summary, secret) {
				t.Errorf("the check keeps the gate's output:\n%s\n%s", title, summary)
			}
			if !strings.Contains(summary, tt.cause) {
				t.Errorf("the check should name the cause %q:\n%s", tt.cause, summary)
			}
		})
	}
}

// A host failure is still a gate failure: kiln run exits ExitFailed on it,
// and the subprocess's own error is still there for the terminal.
func TestAHostFailureStillWrapsTheGatesFailure(t *testing.T) {
	err := proveWith(t, wardenExits(1, "no space left on device\n", false))
	var exit *execx.ExitError
	if !errors.Is(err, ports.ErrHostFailed) || !errors.Is(err, ports.ErrGateFailed) || !errors.As(err, &exit) {
		t.Fatalf("err = %v, want ErrHostFailed wrapping ErrGateFailed and the ExitError", err)
	}
}

// warden prints a step's output on stdout as well as stderr.
func TestAHostFailurePrintedOnStdoutIsSeen(t *testing.T) {
	err := proveWith(t, wardenExits(1, "go: writing build cache: no space left on device\n", true))
	if !errors.Is(err, ports.ErrHostFailed) {
		t.Fatalf("err = %v, want ErrHostFailed", err)
	}
}

// Only a gate rejection is read for the host: a gate that could not take
// its lock, lacked a tool or passed unpublished keeps its own verdict.
func TestOnlyARejectionIsBlamedOnTheHost(t *testing.T) {
	for name, tt := range map[string]struct {
		code int
		want error
	}{
		"contention":  {wardenContention, ports.ErrGateUnavailable},
		"unpublished": {wardenUnpublished, ports.ErrGatePassedUnpublished},
	} {
		t.Run(name, func(t *testing.T) {
			err := proveWith(t, wardenExits(tt.code, "no space left on device\n", false))
			if errors.Is(err, ports.ErrHostFailed) || !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v and no host failure", err, tt.want)
			}
		})
	}
}
