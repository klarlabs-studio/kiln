package mcpsrv

import (
	"slices"
	"testing"

	"go.klarlabs.de/mcp/testutil"
)

// No MCP tool can ask a box to re-run a commit (kiln retry, ADR 0018): every
// tool, called with no arguments and with a box named, runs no command that
// is, or contains, retry.
func TestNoToolRunsKilnRetry(t *testing.T) {
	f := &fake{}
	srv := NewServer(f, "test")
	client := testutil.NewTestClient(t, srv)
	defer client.Close()
	if _, err := client.Initialize(); err != nil {
		t.Fatal(err)
	}
	for _, tool := range srv.Tools() {
		for _, args := range []map[string]any{{}, {"box": "app"}, {"reference": "x", "sha": "abc"}} {
			_, _ = client.CallTool(tool.Name, args)
		}
	}
	if len(f.execs) == 0 {
		t.Fatal("no tool ran a command: the test proves nothing")
	}
	for _, args := range f.execs {
		if slices.Contains(args, "retry") {
			t.Errorf("an MCP tool ran %q", args)
		}
	}
}
