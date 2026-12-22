package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// `kiln box tools-report --acknowledged` lists the records acknowledgements
// replaced (#314), read only: which box clone's, which run took each and how
// it ended, and when it was replaced. Written out, so a placeholder cannot
// pass.
func TestToolsReportListsTheAcknowledgedRecords(t *testing.T) {
	repoWith(t, "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	state := t.TempDir()
	t.Setenv("KILN_TOOLGUARD_DIR", state)

	f := newReportFixture(t, state)
	f.watch(t, "run-41")
	writeTool(t, filepath.Join(f.bin, "go"), "an upgrade")
	f.finish(t, ports.OutcomeFailed)
	if _, err := f.g.Ack(context.Background(), f.repo); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "acknowledged", "junk.json"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	before := snapshotDir(t, state)
	out, errOut, code := capture(t, "box", "tools-report", "--all", "--acknowledged")
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{
		"kept " + filepath.Join(state, "acknowledged") + string(os.PathSeparator),
		"  box clone " + f.repo + ": run run-41, ended failed, replaced ",
		"kept " + filepath.Join(state, "acknowledged", "junk.json") + ": not named <record>-<time>.json",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the list never says %q:\n%s", want, out)
		}
	}

	jsonOut, _, code := capture(t, "box", "tools-report", "--all", "--acknowledged", "--json")
	var parsed []struct {
		File, Repo, RunID, Outcome, Problem string
	}
	if code != ExitOK || json.Unmarshal([]byte(jsonOut), &parsed) != nil || len(parsed) != 2 {
		t.Fatalf("--json: exit %d, %q", code, jsonOut)
	}
	if p := parsed[0]; p.Repo != f.repo || p.RunID != "run-41" || p.Outcome != "failed" || p.Problem != "" {
		t.Errorf("json[0] = %+v", p)
	}
	if after := snapshotDir(t, state); after != before {
		t.Error("listing the archive changed the tool guard's state")
	}

	// One box's: another clone's archived records are not its own.
	other := newReportFixture(t, state)
	empty, _, code := capture(t, "box", "tools-report", "--dir", other.repo, "--acknowledged")
	if code != ExitOK || empty != "no acknowledgement has replaced a record of this box\n" {
		t.Errorf("another box: exit %d, %q", code, empty)
	}
}
