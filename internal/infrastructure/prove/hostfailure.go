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

// hostFailure is the line of a gate's output that says the machine under
// the gate failed, or "" (#298). Only what a commit's own code does not
// cause: the disk full, the docker daemon unreachable, and a read-only file
// system reported by the container runtime. A read-only path a test hit on
// its own, in its sandbox or its fixture, is the commit's failure.
//
// A commit can print one of these lines itself. That buys it nothing but
// the box's backoff in place of the day's wait: the run stays red, and is
// retried until the gate passes or the commit changes.
func hostFailure(output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		l := strings.ToLower(line)
		runtime := strings.Contains(l, "from daemon") || strings.Contains(l, "containerd") || strings.Contains(l, "docker")
		if strings.Contains(l, "no space left on device") ||
			strings.Contains(l, "cannot connect to the docker daemon") ||
			(runtime && strings.Contains(l, "read-only file system")) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// blameHost turns a gate rejection whose output names a host failure into
// ErrHostFailed, wrapping the rejection.
func blameHost(err error, out *tail) error {
	line := hostFailure(out.String())
	if line == "" {
		return err
	}
	return &hostFailed{line: line, err: err}
}

type hostFailed struct {
	line string
	err  error
}

func (h *hostFailed) Error() string {
	return fmt.Sprintf("%s (%s): %s", ports.ErrHostFailed, h.line, h.err)
}

func (h *hostFailed) Unwrap() []error { return []error{ports.ErrHostFailed, h.err} }
