package mcpsrv

import (
	"encoding/json"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// The run record's pipeline entry names the folder a release's plan was
// read from: an absolute path with the box user's name in it (#374). It
// stays on the machine. RunOutput is what kilnd's HTTP API and the MCP
// tools send, so nothing of that entry may reach it.
func TestRunOutputCarriesNothingOfThePipelineSource(t *testing.T) {
	r := run.New("abc1234def567890", "refs/tags/v1.0.0", "tag", false, "o/r")
	r.Pipeline = &run.PipelineSource{
		From: "box checkout at 0ld0ld", Why: "pinned", Operator: true,
		Folder: "/Users/someone/boxes/app", Commit: "0ld0ld0ld",
	}
	raw, err := json.Marshal(FromRun(r))
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"/Users/someone", "boxes/app", "0ld0ld", "pipeline", "operator"} {
		if strings.Contains(string(raw), leaked) {
			t.Errorf("RunOutput carries %q: %s", leaked, raw)
		}
	}
}
