package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/boot"

	"go.klarlabs.de/kiln/internal/interfaces/mcpsrv"
)

// Every CLI command reaches agents as an MCP tool, or says why it does not.
// A new command with neither fails here, so the MCP surface cannot drift
// behind the CLI by omission.
func TestEveryCommandHasAnMCPToolOrAnExemption(t *testing.T) {
	tools := map[string]bool{}
	for _, tool := range mcpsrv.NewServer(&facade{}, "test").Tools() {
		tools[tool.Name] = true
	}
	check := func(what string, p parity, ok bool) {
		t.Helper()
		switch {
		case !ok:
			t.Errorf("%s has no MCP tool and no exemption in mcpParity", what)
		case p.Tool == "" && p.Exempt == "":
			t.Errorf("%s: an entry must name a tool or give a reason", what)
		case p.Tool != "" && !tools[p.Tool]:
			t.Errorf("%s maps to %s, which the MCP server does not register", what, p.Tool)
		}
	}
	for _, name := range commandNames() {
		p, ok := mcpParity[name]
		check("kiln "+name, p, ok)
	}
	for _, action := range boxActions {
		p, ok := boxParity[action]
		check("kiln box "+action, p, ok)
	}
	// And no entry outlives its command.
	for name := range mcpParity {
		if !slices.Contains(commandNames(), name) {
			t.Errorf("mcpParity names %q, which is not a command", name)
		}
	}
}

// A tool backed by a command runs that command: the same output and the
// same exit code an operator gets in a shell.
func TestAToolRunsTheCommandItStandsFor(t *testing.T) {
	repoWith(t, "")
	cliOut, _, cliCode := capture(t, "status", "--list", "3", "--json")

	res := (&facade{}).Exec(t.Context(), []string{"status", "--list", "3", "--json"})
	if res.ExitCode != cliCode || res.Stdout != cliOut {
		t.Errorf("Exec = %+v, CLI = %d %q", res, cliCode, cliOut)
	}
	if !json.Valid([]byte(res.Stdout)) {
		t.Errorf("not JSON: %q", res.Stdout)
	}

	miss := (&facade{}).Exec(t.Context(), []string{"status", "no-such-run"})
	if miss.ExitCode != ExitError || miss.Stderr == "" {
		t.Errorf("a missing run should carry the CLI's exit code and message: %+v", miss)
	}
}

// #136 taught `kiln status` each task's result and its kept files. The JSON
// and the MCP tool say the same, from the same code, so an agent sees what
// an operator sees.
func TestStatusTasksAndKeptFilesReachJSONAndMCP(t *testing.T) {
	repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
prove: {from: warden}
tasks:
  report:
    on: [push]
    run: echo covered > coverage.out
    keep: ["coverage.out"]
`)
	t.Setenv("KILN_WARDEN", fakeBin(t, "warden-pass", passingWarden))
	if _, errOut, code := capture(t, "run", "--sha", "HEAD", "--event", "push", "--quiet"); code != ExitOK {
		t.Fatalf("run failed with %d: %s", code, errOut)
	}

	out, _, code := capture(t, "status", "--json")
	if code != ExitOK {
		t.Fatalf("status --json: %d", code)
	}
	var cli struct {
		Kept map[string][]string `json:"kept"`
	}
	if err := json.Unmarshal([]byte(out), &cli); err != nil {
		t.Fatal(err)
	}
	if len(cli.Kept["report"]) != 1 || !strings.HasSuffix(cli.Kept["report"][0], "coverage.out") {
		t.Errorf("status --json kept = %v\n%s", cli.Kept, out)
	}

	deps, err := boot.Build(t.Context(), boot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mcp, err := (&facade{deps: deps}).Status(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(mcp.Tasks) != 1 || mcp.Tasks[0].Name != "report" || mcp.Tasks[0].Result != "passed" ||
		!slices.Equal(mcp.Tasks[0].Kept, cli.Kept["report"]) {
		t.Errorf("kiln_status tasks = %+v, want the CLI's %v", mcp.Tasks, cli.Kept)
	}
}
