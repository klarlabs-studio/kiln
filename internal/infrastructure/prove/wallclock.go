package prove

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// wallClockSymptoms are what a gate prints when time or the machine, not the
// change, failed it (#304): a timeout or deadline, a process killed or
// signalled, a worker that stopped answering, memory or file handles run
// out, a service not up yet or a socket lost (Node's error codes included,
// so an npm registry fetch that timed out is the machine's). Broad on purpose: a line that might be the load
// keeps a rejection under load inconclusive.
var wallClockSymptoms = []string{
	"timeout", "timed out", "deadline", "exceeded", "killed", "signal:", "context canceled",
	"took too long", "not respond", "out of memory", "cannot allocate memory",
	"resource temporarily unavailable", "too many open files", "connection refused", "connection reset",
	"etimedout", "econnreset", "econnrefused", "esockettimedout", "socket hang up", "eai_again",
}

// symptomLineBytes bounds the unfinished line kept between writes. A longer
// line is checked as it stands and only its end kept, so a symptom split
// across the cut is still seen.
const symptomLineBytes = 64 << 10

// symptoms reads one stream of a gate's whole output, line by line as it streams, for a
// wall-clock symptom. The whole output, not a tail: go test's timeout panic
// comes before a stack dump longer than any tail kiln keeps. One per stream:
// stdout and stderr interleave, and a line split across writes on one of them
// is still one line.
type symptoms struct {
	mu      sync.Mutex
	partial []byte
	seen    bool
}

func (s *symptoms) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen {
		return len(p), nil
	}
	s.partial = append(s.partial, p...)
	for {
		i := bytes.IndexByte(s.partial, '\n')
		if i < 0 {
			break
		}
		s.check(s.partial[:i])
		s.partial = s.partial[i+1:]
	}
	if len(s.partial) > symptomLineBytes {
		s.check(s.partial)
		s.partial = append([]byte(nil), s.partial[len(s.partial)-64:]...)
	}
	return len(p), nil
}

func (s *symptoms) check(line []byte) {
	l := strings.ToLower(string(line))
	for _, w := range wallClockSymptoms {
		if strings.Contains(l, w) {
			s.seen = true
			return
		}
	}
}

// Seen reports whether any of the output showed a wall-clock symptom.
func (s *symptoms) Seen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.seen {
		s.check(s.partial)
	}
	return s.seen
}

// markNoTimeout marks a gate rejection whose output, on none of its streams,
// showed a wall-clock symptom with ports.ErrNoTimeoutSeen, keeping its
// message. A host failure (#298) keeps its own meaning and is not marked.
func markNoTimeout(err error, streams ...*symptoms) error {
	if errors.Is(err, ports.ErrHostFailed) {
		return err
	}
	for _, s := range streams {
		if s.Seen() {
			return err
		}
	}
	return noTimeout{err}
}

type noTimeout struct{ err error }

func (n noTimeout) Error() string   { return n.err.Error() }
func (n noTimeout) Unwrap() []error { return []error{ports.ErrNoTimeoutSeen, n.err} }

// orDiscard is out, or io.Discard where the caller asked for no output.
func orDiscard(out io.Writer) io.Writer {
	if out == nil {
		return io.Discard
	}
	return out
}
