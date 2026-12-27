package cli

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/publish"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
	"go.klarlabs.de/kiln/internal/interfaces/mcpsrv"
	"go.klarlabs.de/kiln/internal/version"
)

// runMCP serves the agent surface over stdio.
func runMCP(ctx context.Context, args []string, io IO) error {
	fs := newFlagSet("mcp", io)
	dir := fs.String("dir", "", "repository directory")
	pipelinePath := fs.String("pipeline", "", "pipeline file (default <dir>/.kiln.yaml)")
	if err := fs.Parse(args); err != nil {
		return wrapExit(ExitUsage, err)
	}
	if sub := fs.Arg(0); sub != "serve" {
		return failWith(ExitUsage, "usage: kiln mcp serve")
	}

	// Output is nil on purpose. Subprocess output must not reach stdout, which
	// belongs to the JSON-RPC stream; the structured log on stderr is where an
	// operator watches a run from.
	deps, err := boot.Build(ctx, boot.Options{Dir: *dir, PipelinePath: *pipelinePath})
	if err != nil {
		return wrapExit(ExitConfig, err)
	}

	return mcpsrv.Serve(ctx, &facade{deps: deps}, version.Version)
}

// facade adapts the assembled graph to the MCP surface.
type facade struct{ deps *boot.Deps }

func (f *facade) AllowPrivilegedRun() bool { return f.deps.Env.MCPAllowRun }

func (f *facade) Doctor(ctx context.Context) (mcpsrv.DoctorOutput, error) {
	d := f.deps
	out := mcpsrv.DoctorOutput{
		Directory:      d.Dir,
		PipelineFound:  d.PipelineFound,
		Routing:        map[string][]string{},
		Toolchain:      map[string]bool{},
		ChecksEnabled:  d.ChecksEnabled(),
		ProvenanceSkip: len(d.Env.TrustedKeys) > 0,
		Dry:            d.Dry(),
	}
	out.Repository = d.RepoName()
	if d.RepoErr != nil {
		out.Warnings = append(out.Warnings,
			"github repository unknown: checks are off and every pull request is treated as a fork")
	}

	for _, event := range []string{"pull_request", "push", "tag"} {
		steps := d.Pipeline.Steps(event)
		names := make([]string, len(steps))
		for i, s := range steps {
			names[i] = string(s)
		}
		out.Routing[event] = names
	}

	out.Toolchain[d.Env.Warden] = f.installed(d.Env.Warden)
	switch {
	case out.Toolchain[d.Env.Warden]:
	case !d.Pipeline.FromStatement():
		out.Problems = append(out.Problems,
			d.Env.Warden+" is not installed: kiln cannot pass a commit without the gate")
	case !d.Pipeline.WantsPublish() || d.Dry():
		// Built from statements: no gate runs, and nothing is published
		// that would carry warden's source summary.
	case strings.EqualFold(d.Env.WardenSigner, "ssh"):
		out.Problems = append(out.Problems, d.Env.Warden+" is not installed: the box signs source summaries "+
			"with an SSH key, which warden makes, so every publish fails")
	default:
		out.Warnings = append(out.Warnings, d.Env.Warden+" is not installed: no gate runs on this box, "+
			"but no source summary will be attached to what it publishes")
	}
	if d.Pipeline.Prove.Nox {
		out.Toolchain[d.Env.Nox] = f.installed(d.Env.Nox)
		if !out.Toolchain[d.Env.Nox] {
			out.Problems = append(out.Problems, "prove.nox is on but "+d.Env.Nox+" is not installed")
		}
	}

	if d.Pipeline.WantsPublish() && !d.Dry() {
		for _, tool := range f.publishTools() {
			out.Toolchain[tool] = f.installed(tool)
			if !out.Toolchain[tool] {
				out.Problems = append(out.Problems, tool+" is not installed but an event routes to publish")
			}
		}
	}

	for _, artifact := range d.Pipeline.Publish {
		out.Artifacts = append(out.Artifacts, artifactSummary(artifact))
		if artifact.Kind != config.KindImage {
			continue
		}
		if out.Image == "" {
			out.Image = artifact.Image
		}
		if plan, err := publish.BuildPlan(artifact, placeholderSHA, "refs/heads/main", true); err == nil {
			out.Tags = append(out.Tags, plan.Refs()...)
		}
	}
	if !d.PipelineFound {
		out.Warnings = append(out.Warnings,
			"no .kiln.yaml: kiln will prove every event and publish nothing")
	}
	if len(d.Env.TrustedKeys) == 0 {
		out.Warnings = append(out.Warnings,
			"no KILN_TRUSTED_KEYS: every run re-proves rather than trusting an existing warden note")
	}
	if d.Pipeline.Wants("pull_request", config.StepPublish) {
		out.Warnings = append(out.Warnings,
			"on.pull_request lists publish: the isolation policy always suppresses it")
	}
	_ = ctx
	return out, nil
}

// publishTools names the binaries the configured artifact kinds need. cosign
// is always in the list: every kind kiln publishes is signed.
func (f *facade) publishTools() []string {
	tools := []string{"cosign"}
	for _, a := range f.deps.Pipeline.Publish {
		switch a.Kind {
		case config.KindBinaries:
			tools = append(tools, "goreleaser")
		default:
			tools = append(tools, "docker")
		}
	}
	slices.Sort(tools)
	return slices.Compact(tools)
}

// artifactSummary describes one pipeline entry for an agent.
func artifactSummary(a config.Artifact) mcpsrv.ArtifactSummary {
	s := mcpsrv.ArtifactSummary{Kind: string(a.Kind), On: a.On}
	if a.Kind == config.KindBinaries {
		s.Target = a.From + " (" + a.Config + ")"
		return s
	}
	s.Target = a.Image
	return s
}

// placeholderSHA lets doctor render a representative tag plan without needing
// a real commit. It is never used for anything that touches a registry.
const placeholderSHA = "0000000000000000000000000000000000000000"

func (f *facade) installed(name string) bool {
	_, err := f.deps.Runner.LookPath(name)
	return err == nil
}

// Status reads a run the way `kiln status` does, from the served
// repository's ledger or, with box set, from an installed box's.
func (f *facade) Status(ctx context.Context, id, box string) (mcpsrv.RunOutput, error) {
	ledger := f.deps.Store
	if box != "" {
		b, err := selectBox(ctx, box, f.deps.Dir)
		if err != nil {
			return mcpsrv.RunOutput{}, err
		}
		ledger = store.NewFile(b.Ledger)
	}
	r, err := lookup(ledger, id)
	if err != nil {
		return mcpsrv.RunOutput{}, err
	}
	out := mcpsrv.FromRun(r)
	kept := keptFiles(r, filepath.Dir(ledger.Path()))
	for _, t := range r.Tasks {
		out.Tasks = append(out.Tasks, mcpsrv.TaskOutput{Name: t.Name, Result: taskLabel(t), Kept: kept[t.Name]})
	}
	return out, nil
}

func (f *facade) Run(ctx context.Context, in mcpsrv.RunRequest) (mcpsrv.RunOutput, error) {
	d := f.deps

	// An agent asks for a build; the clone says what the build is. A push
	// or tag claim the clone does not bear out is refused, as kilnd refuses
	// it (boot.CheckClaim).
	claim, err := d.CheckClaim(ctx, in.Event, in.Ref, in.SHA)
	if err != nil {
		return mcpsrv.RunOutput{}, err
	}
	// The commit the claim was checked for: in.SHA resolved again could
	// name another commit by now (#220 review B2).
	sha, claimedRef := claim.SHA, claim.Ref

	fork := in.Fork
	if !fork && in.Event == isolation.EventPullRequest {
		if in.PR > 0 {
			fork = d.ResolvePullFork(ctx, in.PR)
		} else {
			// An agent that cannot name the pull request cannot vouch for it.
			fork = boot.ForkUnknown
		}
	}

	ref := claimedRef
	if ref == "" && in.Event == isolation.EventPullRequest && in.PR > 0 {
		ref = "refs/pull/" + strconv.Itoa(in.PR) + "/head"
	}

	// The same locks kiln run takes, in the same order: the checkout first,
	// then a machine build slot. Without them an agent's build races a box
	// tick's worktrees and ledger writes on the same repository.
	holder := "kiln mcp run " + d.Dir + " --sha " + run.ShortSHA(sha)
	var out mcpsrv.RunOutput
	err = withRepoLock(d.Dir, "kiln mcp run --sha "+run.ShortSHA(sha),
		busyErr,
		func() error {
			entry := handEntry(ctx, d, holder, ref, sha, in.Event)
			// An agent's call keeps the usual wait, a tag's too: a tool call
			// that blocks for hours helps nobody (#399).
			return withBuildSlot(ctx, slotGate{Gate: admissionGate(d)}, entry, func(slot ports.BuildSlot) error {
				r, execErr := d.Engine.Execute(ctx, engine.Request{
					Slot:     slot,
					SHA:      sha,
					Event:    in.Event,
					Fork:     fork,
					Ref:      ref,
					Repo:     repoName(d),
					Dir:      d.Dir,
					Pipeline: d.Pipeline,
					ByHand:   true,
				})
				out = mcpsrv.FromRun(r)
				return execErr
			})
		})
	return out, err
}
