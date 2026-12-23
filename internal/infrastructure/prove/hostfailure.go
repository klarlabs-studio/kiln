package prove

import (
	"fmt"
	"io"
	"strings"
	"sync"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// hostTailBytes is how much of the gate's last output kiln keeps to read a
// host failure from: the failing step's last lines, not the whole log.
const hostTailBytes = 64 << 10

// tail keeps the last hostTailBytes written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - hostTailBytes; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// teeTail is out with a tail beside it; out may be nil.
func teeTail(out io.Writer) (io.Writer, *tail) {
	t := &tail{}
	if out == nil {
		return t, t
	}
	return io.MultiWriter(out, t), t
}

// hostFailure is the cause a gate's output names when the machine under the
// gate failed, or "" (#298): a fixed label, never the line itself, because
// the line is the gate's own output and can carry a secret, a registry URL
// with its token, into the run ledger and the check (#56). Only what a commit's own code does not
// cause: the disk full, the docker daemon unreachable, a read-only file
// system reported by the container runtime, and git refused a worktree
// under a .git the box keeps read-only. A read-only path a test hit on
// its own, in its sandbox or its fixture, is the commit's failure.
//
// A commit can print one of these lines itself. That buys it nothing but
// the box's backoff in place of the day's wait: the run stays red, and is
// retried until the gate passes or the commit changes.
func hostFailure(output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		l := strings.ToLower(line)
		runtime := strings.Contains(l, "from daemon") || strings.Contains(l, "containerd") || strings.Contains(l, "docker")
		switch {
		case strings.Contains(l, "no space left on device"):
			return causeDiskFull
		case strings.Contains(l, "cannot connect to the docker daemon"):
			return causeDockerGone
		case runtime && strings.Contains(l, "read-only file system"):
			return causeRuntimeReadOnly
		case strings.Contains(l, "could not create directory of") && strings.Contains(l, "/.git/worktrees/") &&
			strings.Contains(l, "permission denied"):
			// git refused to register a worktree in a .git the box keeps
			// read-only (Landlock, for a run without secrets): the box's
			// layout, nothing the commit did (#345).
			return causeWorktreeRefused
		}
	}
	return ""
}

// The causes a host failure names.
const (
	causeDiskFull        = "the disk was full"
	causeDockerGone      = "the docker daemon could not be reached"
	causeRuntimeReadOnly = "the container runtime's disk was read-only"
	causeWorktreeRefused = "git could not register a worktree under the repository's .git"
)

// blameHost turns a gate rejection whose output names a host failure into
// ErrHostFailed, wrapping the rejection.
func blameHost(err error, out *tail) error {
	cause := hostFailure(out.String())
	if cause == "" {
		return err
	}
	return &hostFailed{cause: cause, err: err}
}

type hostFailed struct {
	cause string
	err   error
}

func (h *hostFailed) Error() string {
	return fmt.Sprintf("%s (%s): %s", ports.ErrHostFailed, h.cause, h.err)
}

// HostCause is the fixed cause, for the check (ports.HostFailure).
func (h *hostFailed) HostCause() string { return h.cause }

func (h *hostFailed) Unwrap() []error { return []error{ports.ErrHostFailed, h.err} }
