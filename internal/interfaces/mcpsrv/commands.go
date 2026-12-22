package mcpsrv

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// CommandResult is what one kiln command printed and how it exited.
type CommandResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// exitUsage is the CLI's usage exit code. A tool that hits it was called
// with arguments the command refuses, which the agent has to fix.
const exitUsage = 64

// CommandOutput is a tool's answer from a kiln command: the command, its
// exit code (the CLI's: 0 ok, 1 error, 2 failed, 3 config, 69 not ready,
// 75 busy), and its output, parsed when it is JSON.
type CommandOutput struct {
	Command  []string `json:"command"`
	ExitCode int      `json:"exit_code"`
	Result   any      `json:"result,omitempty"`
	Output   string   `json:"output,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// execTool runs a command through the facade. A non-zero exit is a result,
// not a protocol error, as with kiln_run: a verification that failed is the
// answer the agent asked for. Only a usage error is raised, with the CLI's
// message, because the agent must change the call.
func execTool(ctx context.Context, f Facade, args []string) (CommandOutput, error) {
	res := f.Exec(ctx, args)
	out := CommandOutput{
		Command:  append([]string{"kiln"}, args...),
		ExitCode: res.ExitCode,
		Error:    strings.TrimSpace(res.Stderr),
	}
	if res.ExitCode == exitUsage {
		return out, VisibleError(errors.New(out.Error))
	}
	var parsed any
	if trimmed := strings.TrimSpace(res.Stdout); trimmed != "" && json.Unmarshal([]byte(trimmed), &parsed) == nil {
		out.Result = parsed
	} else {
		out.Output = res.Stdout
	}
	return out, nil
}

// flag renders --name=value, so a value can never be read as a flag.
func flag(args []string, name, value string) []string {
	if value == "" {
		return args
	}
	return append(args, "--"+name+"="+value)
}

type (
	// RunsInput is kiln_runs.
	RunsInput struct {
		Limit int    `json:"limit,omitempty" jsonschema:"description=How many of the most recent runs (default 10, at most 100)"`
		Box   string `json:"box,omitempty" jsonschema:"description=Read an installed box's ledger: its name from kiln_boxes, or auto for the box watching this repository"`
	}
	// BoxesInput is kiln_boxes.
	BoxesInput struct{}
	// BoxLogInput is kiln_box_log.
	BoxLogInput struct {
		Box   string `json:"box,omitempty" jsonschema:"description=The box, by name, or auto for the box watching this repository; omit for this repository's own box log"`
		Lines int    `json:"lines,omitempty" jsonschema:"description=How many of the last lines (default 200, at most 2000)"`
	}
	// ToolsReportInput is kiln_tools_report.
	ToolsReportInput struct {
		Box string `json:"box,omitempty" jsonschema:"description=The box, by name, or auto for the box watching this repository; omit for every box's records"`
		// Acknowledged lists the records acknowledgements replaced, as kept
		// (#314), instead of the live records.
		Acknowledged bool `json:"acknowledged,omitempty" jsonschema:"description=List the records acknowledgements replaced, as kept, instead of the live records"`
	}
	// VerifyInput is kiln_verify.
	VerifyInput struct {
		Reference   string `json:"reference" jsonschema:"required,description=Image reference to verify, e.g. ghcr.io/acme/app@sha256:..."`
		Policy      string `json:"policy,omitempty" jsonschema:"description=Verification policy file; excludes the key and identity fields"`
		Key         string `json:"key,omitempty" jsonschema:"description=Cosign public key(s), comma-separated while a key rotates"`
		Identity    string `json:"identity,omitempty" jsonschema:"description=Certificate identity for keyless verification"`
		Issuer      string `json:"issuer,omitempty" jsonschema:"description=Certificate OIDC issuer for keyless verification"`
		TrustedRoot string `json:"trusted_root,omitempty" jsonschema:"description=Sigstore trusted root for a private transparency log"`
		TrustedKeys string `json:"trusted_keys,omitempty" jsonschema:"description=Comma-separated warden signers the note must match"`
		Dir         string `json:"dir,omitempty" jsonschema:"description=Local clone to read the source commit's warden note from"`
		Bundle      string `json:"bundle,omitempty" jsonschema:"description=Verify offline from a directory cosign save --dir wrote; needs a pinned trusted root (trusted_root or the policy's)"`
	}
	// PlanInput is kiln_plan.
	PlanInput struct {
		SHA string `json:"sha,omitempty" jsonschema:"description=Commit to plan for (default HEAD)"`
		Ref string `json:"ref,omitempty" jsonschema:"description=Ref to plan for (default refs/heads/main), e.g. refs/tags/v1.2.0"`
	}
	// AttestInput is kiln_attest.
	AttestInput struct {
		Subject    string `json:"subject" jsonschema:"required,description=Artifact as name@sha256:..."`
		Commit     string `json:"commit" jsonschema:"required,description=Source commit the artifact was built from"`
		Repo       string `json:"repo" jsonschema:"required,description=Source repository as owner/name"`
		Builder    string `json:"builder" jsonschema:"required,description=The platform that built it"`
		Ref        string `json:"ref,omitempty" jsonschema:"description=Git ref that triggered the build"`
		Event      string `json:"event,omitempty" jsonschema:"description=push, tag or pull_request (default push)"`
		Kind       string `json:"kind,omitempty" jsonschema:"description=image or binaries (default image)"`
		Gate       string `json:"gate,omitempty" jsonschema:"description=The source gate that passed this commit, e.g. warden"`
		Invocation string `json:"invocation,omitempty" jsonschema:"description=An id for this build"`
	}
)

func bounded(n, def, max int) int {
	switch {
	case n <= 0:
		return def
	case n > max:
		return max
	default:
		return n
	}
}

func runsArgs(in RunsInput) []string {
	args := []string{"status", "--json", "--list=" + strconv.Itoa(bounded(in.Limit, 10, 100))}
	return flag(args, "box", in.Box)
}

func boxLogArgs(in BoxLogInput) []string {
	args := []string{"box", "log", "--lines=" + strconv.Itoa(bounded(in.Lines, 200, 2000))}
	return flag(args, "box", in.Box)
}

func toolsReportArgs(in ToolsReportInput) []string {
	args := []string{"box", "tools-report", "--json"}
	if in.Acknowledged {
		args = append(args, "--acknowledged")
	}
	if in.Box == "" {
		return append(args, "--all")
	}
	return flag(args, "box", in.Box)
}

func verifyArgs(in VerifyInput) []string {
	args := []string{"verify", "--json"}
	args = flag(args, "policy", in.Policy)
	args = flag(args, "key", in.Key)
	args = flag(args, "identity", in.Identity)
	args = flag(args, "issuer", in.Issuer)
	args = flag(args, "trusted-root", in.TrustedRoot)
	args = flag(args, "trusted-keys", in.TrustedKeys)
	args = flag(args, "dir", in.Dir)
	args = flag(args, "bundle", in.Bundle)
	return append(args, "--", in.Reference)
}

func planArgs(in PlanInput) []string {
	args := []string{"doctor", "--config-only"}
	args = flag(args, "sha", in.SHA)
	return flag(args, "ref", in.Ref)
}

func attestArgs(in AttestInput) []string {
	args := []string{"attest"}
	for _, kv := range [][2]string{
		{"subject", in.Subject}, {"commit", in.Commit}, {"repo", in.Repo}, {"builder", in.Builder},
		{"ref", in.Ref}, {"event", in.Event}, {"kind", in.Kind}, {"gate", in.Gate}, {"invocation", in.Invocation},
	} {
		args = flag(args, kv[0], kv[1])
	}
	return args
}
