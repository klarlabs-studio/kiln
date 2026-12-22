package cli

import (
	"bytes"
	"context"

	"go.klarlabs.de/kiln/internal/interfaces/mcpsrv"
)

// parity says how a CLI command reaches an agent: through an MCP tool, or
// not at all, and then why. TestEveryCommandHasAnMCPToolOrAnExemption fails
// for a command that has neither.
type parity struct {
	Tool   string
	Exempt string
}

// Exemptions are the commands that would change the machine, hand out or
// store a credential, run for ever, or publish. Publishing stays with the
// boxes; kiln_run itself refuses push and tag unless KILN_MCP_ALLOW_RUN=1.
var mcpParity = map[string]parity{
	"version": {Exempt: "the server's initialize response carries the version"},
	"help":    {Exempt: "each tool's description is its help"},
	"login":   {Exempt: "stores a GitHub token in the keychain, interactively"},
	"app":     {Exempt: "registers a GitHub App through a browser and writes its private key"},
	"init":    {Exempt: "writes .kiln.yaml into the repository; an agent edits the file and checks it with kiln_doctor and kiln_plan"},
	"box":     {Tool: "kiln_boxes"},
	"doctor":  {Tool: "kiln_doctor"},
	"run":     {Tool: "kiln_run"},
	"watch":   {Exempt: "a long-running loop that fetches, builds and publishes: the boxes' job"},
	"poll":    {Exempt: "a long-running loop that fetches, builds and publishes: the boxes' job"},
	"status":  {Tool: "kiln_status"},
	"retry": {Exempt: "the operator's own request to re-run a commit (ADR 0018): an agent that could make it " +
		"would make a box run work nobody asked for"},
	"attest":  {Tool: "kiln_attest"},
	"verify":  {Tool: "kiln_verify"},
	"prune":   {Exempt: "deletes docker build cache and kiln's caches on the machine"},
	"mcp":     {Exempt: "the MCP server itself"},
	"signing": {Exempt: "creates and reads signing identities in the keychain and writes signing keys: the operator's, never an agent's"},
}

// boxParity is mcpParity for the verbs of `kiln box`.
var boxParity = map[string]parity{
	"install":      {Exempt: "installs a launchd or systemd schedule: the operator's decision, not an agent's"},
	"uninstall":    {Exempt: "removes a box's schedule, which stops its CI and deploys"},
	"status":       {Tool: "kiln_boxes"},
	"list":         {Tool: "kiln_boxes"},
	"log":          {Tool: "kiln_box_log"},
	"ack-tools":    {Exempt: "accepts binaries on PATH that trusted runs then execute with secrets: the operator's judgement, not an agent's"},
	"tools-report": {Tool: "kiln_tools_report"},
}

// Exec runs one kiln command in this process and returns what a shell would
// see. The MCP tools that stand for a command call this, so they share the
// command's code path, output and exit codes instead of reimplementing it.
func (f *facade) Exec(ctx context.Context, args []string) mcpsrv.CommandResult {
	var out, errb bytes.Buffer
	code := Main(ctx, args, IO{Out: &out, Err: &errb})
	return mcpsrv.CommandResult{ExitCode: code, Stdout: out.String(), Stderr: errb.String()}
}
