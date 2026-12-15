package cli

import (
	"bytes"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/watch"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// A republished proof is not a build: the tick says no gate ran (#188).
func TestATickSaysAProofWasRepublishedNotBuilt(t *testing.T) {
	job := watch.Job{SHA: "777240e0000000", Label: "pr/118"}
	r := &run.Run{Republished: true, Skipped: true, Timing: &run.Timing{Publication: "1.2s"}}
	var out bytes.Buffer
	printTick(IO{Out: &out, Err: &out}, watch.Result{
		Discovered: []watch.Job{job},
		Executed:   []watch.Outcome{{Job: job, Run: r}},
	}, false)

	if got := out.String(); !strings.Contains(got, "publish") || !strings.Contains(got, "no gate ran") ||
		strings.Contains(got, "built ") {
		t.Errorf("tick output = %q", got)
	}
}
