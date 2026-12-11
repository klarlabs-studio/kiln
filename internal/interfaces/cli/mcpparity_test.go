package cli

import (
	"encoding/json"
	"slices"
	"testing"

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
