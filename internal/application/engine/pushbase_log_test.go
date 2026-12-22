package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

// pushBaseLines are the run's log lines that say where the push base came
// from, decoded.
func pushBaseLines(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if !strings.Contains(line, pushBaseFromHistory) {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		out = append(out, m)
	}
	return out
}

// When the tree key's push base comes from history instead of the forge's
// record of the push, the run says so at Info, with why (#282): before, the
// fallback was logged at Debug, or not at all, and an operator could not
// tell which base a run used.
func TestThePushBaseFallingBackToHistoryIsLoggedAtInfo(t *testing.T) {
	const before = "1111111111111111111111111111111111111111"
	for name, c := range map[string]struct {
		pushes *pushes // nil: no forge to ask
		ref    string
		why    string // in the line's "why"; "" when nothing is logged
	}{
		"the forge's before":  {&pushes{before: map[string]string{sha: before}}, "refs/heads/main", ""},
		"no forge to ask":     {nil, "refs/heads/main", "no forge to ask"},
		"the forge errs":      {&pushes{err: errors.New("github: GET /activity: 503")}, "refs/heads/main", "503"},
		"no record of it":     {&pushes{before: map[string]string{}}, "refs/heads/main", "no push of this commit"},
		"older than it reads": {&pushes{err: fmt.Errorf("%w: past 1000 entries", errBeyond)}, "refs/heads/main", "past 1000 entries"},
	} {
		t.Run(name, func(t *testing.T) {
			tp := reusable()
			h, _ := treeHarness(t, tp)
			h.engine.Pushes = nil
			if c.pushes != nil {
				h.engine.Pushes = c.pushes
			}
			var logs bytes.Buffer
			h.engine.Log = obs.NewTo(&logs, "info")

			_, _ = h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, c.ref))

			lines := pushBaseLines(t, &logs)
			if c.why == "" {
				if len(lines) != 0 {
					t.Fatalf("logged a fallback when the forge answered: %v", lines)
				}
				return
			}
			if len(lines) != 1 {
				t.Fatalf("logged %d push-base fallback lines at info, want 1:\n%s", len(lines), logs.String())
			}
			if lvl := lines[0]["level"]; lvl != "info" {
				t.Errorf("level = %v, want info", lvl)
			}
			if why, _ := lines[0]["why"].(string); !strings.Contains(why, c.why) {
				t.Errorf("why = %q, want it to say %q", why, c.why)
			}
		})
	}
}

// errBeyond stands in for the forge adapter's "older than the activity it
// reads"; the engine treats it as any other reason to measure from history.
var errBeyond = errors.New("the push is not among the ref's latest activity kiln reads")
