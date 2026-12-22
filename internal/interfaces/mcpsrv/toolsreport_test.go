package mcpsrv

import (
	"slices"
	"testing"

	"go.klarlabs.de/mcp/testutil"
)

// kiln_tools_report is `kiln box tools-report --json` (#179): every box's
// records without a box, one box's with it. A box name is a flag value,
// never a flag of its own.
func TestToolsReportArgs(t *testing.T) {
	for name, c := range map[string]struct {
		in   ToolsReportInput
		want []string
	}{
		"every box": {ToolsReportInput{}, []string{"box", "tools-report", "--json", "--all"}},
		"one box":   {ToolsReportInput{Box: "app"}, []string{"box", "tools-report", "--json", "--box=app"}},
		"auto":      {ToolsReportInput{Box: "auto"}, []string{"box", "tools-report", "--json", "--box=auto"}},
		"a flag as a name": {ToolsReportInput{Box: "--all"},
			[]string{"box", "tools-report", "--json", "--box=--all"}},
		"every box's archive": {ToolsReportInput{Acknowledged: true},
			[]string{"box", "tools-report", "--json", "--acknowledged", "--all"}},
		"one box's archive": {ToolsReportInput{Box: "app", Acknowledged: true},
			[]string{"box", "tools-report", "--json", "--acknowledged", "--box=app"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := toolsReportArgs(c.in); !slices.Equal(got, c.want) {
				t.Errorf("args = %q, want %q", got, c.want)
			}
		})
	}
}

// The tool is registered read-only, and a call through the MCP protocol
// runs exactly the report, with the box the agent named or none: it can
// read the evidence, never acknowledge it.
func TestToolsReportIsARegisteredReadOnlyTool(t *testing.T) {
	registered := false
	for _, tool := range NewServer(&fake{}, "test").Tools() {
		if tool.Name != "kiln_tools_report" {
			continue
		}
		registered = true
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint == nil || !*tool.Annotations.ReadOnlyHint {
			t.Error("kiln_tools_report is not marked read-only")
		}
	}
	if !registered {
		t.Fatal("kiln_tools_report is not registered")
	}

	for name, c := range map[string]struct {
		args map[string]any
		want []string
	}{
		"every box": {map[string]any{}, []string{"box", "tools-report", "--json", "--all"}},
		"one box":   {map[string]any{"box": "app"}, []string{"box", "tools-report", "--json", "--box=app"}},
		"the archive": {map[string]any{"acknowledged": true},
			[]string{"box", "tools-report", "--json", "--acknowledged", "--all"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fake{exec: CommandResult{Stdout: `[]`}}
			client := testutil.NewTestClient(t, NewServer(f, "test"))
			defer client.Close()
			if _, err := client.Initialize(); err != nil {
				t.Fatal(err)
			}
			if _, err := client.CallTool("kiln_tools_report", c.args); err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if len(f.execs) != 1 || !slices.Equal(f.execs[0], c.want) {
				t.Errorf("ran %q, want exactly %q", f.execs, c.want)
			}
		})
	}
}
