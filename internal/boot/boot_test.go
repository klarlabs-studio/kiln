package boot

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/gocache"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/publish"
)

const pipeline = `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove, publish]
publish:
  - kind: image
    image: ghcr.io/felixgeelhaar/glossa-api
    tags: [sha, latest]
`

func env(t *testing.T) envconfig.Env {
	t.Helper()
	return envconfig.Env{
		DB:       ".kiln/state.json",
		Warden:   "warden",
		Nox:      "nox",
		Addr:     envconfig.DefaultAddr,
		LogLevel: "fatal",
		// Boot reads every tool guard record (#167). The default directory
		// is the cache of the user running the suite, on a machine with
		// boxes a live box's: what an untrusted run recorded there would
		// fail these tests, or pass them for the wrong reason.
		ToolGuardDir: t.TempDir(),
		// And every git guard record (#141), which since #237 outlive their
		// run; a test's must not reach a live box either (#263).
		GitGuardDir: t.TempDir(),
	}
}

func build(t *testing.T, dir string, e envconfig.Env) *Deps {
	t.Helper()
	deps, err := Build(t.Context(), Options{Dir: dir, Env: &e, Log: obs.Discard()})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return deps
}

func TestBuildOnARepositoryWithAPipeline(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	repo.Write(".kiln.yaml", pipeline)

	deps := build(t, repo.Dir, env(t))

	if !deps.PipelineFound {
		t.Error("PipelineFound = false")
	}
	if deps.Pipeline.Publish[0].Image != "ghcr.io/felixgeelhaar/glossa-api" {
		t.Errorf("image = %q", deps.Pipeline.Publish[0].Image)
	}
	if deps.Engine == nil || deps.Store == nil || deps.Checks == nil {
		t.Errorf("graph incomplete: %+v", deps)
	}
}

// #263: the git guard keeps its records where the box's settings say, as
// the tool guard does. With the default, kilnd's tests wrote theirs into the
// cache of the user running the suite, which every live box of that user
// reads before each trusted run.
func TestTheGitGuardKeepsItsRecordsWhereTheSettingsSay(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	deps := build(t, repo.Dir, e)

	w, err := deps.Engine.GitGuard.Watch(t.Context(), repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	if records, _ := filepath.Glob(filepath.Join(e.GitGuardDir, "*.json")); len(records) != 1 {
		t.Errorf("records in %s: %v, want the watch's one", e.GitGuardDir, records)
	}
}

func TestBuildWithoutAPipelineStillProves(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")

	deps := build(t, repo.Dir, env(t))

	if deps.PipelineFound {
		t.Error("PipelineFound = true with no file")
	}
	// A library repository is still gated and still reports a Check.
	if !deps.Pipeline.Wants("push", "prove") {
		t.Error("the default pipeline must prove")
	}
	if deps.Pipeline.WantsPublish() {
		t.Error("the default pipeline must not publish")
	}
}

func TestBuildRejectsAMalformedPipeline(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	repo.Write(".kiln.yaml", "apiVersion: kiln.klarlabs.de/v1\nkind: Pipeline\ndeploy: {}\n")

	e := env(t)
	_, err := Build(t.Context(), Options{Dir: repo.Dir, Env: &e, Log: obs.Discard()})

	if err == nil || !strings.Contains(err.Error(), "RollOps") {
		t.Errorf("err = %v, want the CD-key rejection", err)
	}
}

func TestBuildRejectsANonRepository(t *testing.T) {
	e := env(t)
	_, err := Build(t.Context(), Options{Dir: t.TempDir(), Env: &e, Log: obs.Discard()})

	if err == nil || !strings.Contains(err.Error(), "not a git repository") {
		t.Errorf("err = %v", err)
	}
}

func TestBuildRejectsAMissingExplicitPipeline(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")

	e := env(t)
	// An explicitly named pipeline that does not exist is a mistake worth
	// stopping for, unlike a missing default one.
	_, err := Build(t.Context(), Options{
		Dir: repo.Dir, PipelinePath: filepath.Join(repo.Dir, "nope.yaml"), Env: &e, Log: obs.Discard(),
	})
	if err == nil {
		t.Error("Build accepted a --pipeline path that does not exist")
	}
}

func TestRelativeLedgerLandsInsideTheRepository(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")

	deps := build(t, repo.Dir, env(t))

	// A cron entry whose working directory differs from the checkout must not
	// keep a second, always-empty ledger and rebuild everything every tick.
	want := filepath.Join(repo.Dir, ".kiln", "state.json")
	if deps.Store.Path() != want {
		t.Errorf("ledger at %q, want %q", deps.Store.Path(), want)
	}
}

func TestAbsoluteLedgerIsRespected(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.DB = filepath.Join(t.TempDir(), "shared.json")

	deps := build(t, repo.Dir, e)

	if deps.Store.Path() != e.DB {
		t.Errorf("ledger at %q, want %q", deps.Store.Path(), e.DB)
	}
}

func TestNoTokenMeansNoChecksAndNoClient(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")

	deps := build(t, repo.Dir, env(t))

	if deps.ChecksEnabled() {
		t.Error("ChecksEnabled = true without a token")
	}
	if deps.GitHub != nil {
		t.Error("a client was built with no token")
	}
	// Gate the commit, print the result, tell nobody — rather than fail.
	if _, ok := deps.Checks.(ports.NoopReporter); !ok {
		t.Errorf("reporter = %T, want ports.NoopReporter", deps.Checks)
	}
}

func TestTokenAndRepositoryEnableChecks(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.Token = "ghp_x"
	e.Repository = "klarlabs-studio/kiln"

	deps := build(t, repo.Dir, e)

	if !deps.ChecksEnabled() {
		t.Fatalf("ChecksEnabled = false (repo=%v err=%v)", deps.Repo, deps.RepoErr)
	}
	if deps.Repo.String() != "klarlabs-studio/kiln" {
		t.Errorf("Repo = %s", deps.Repo)
	}
}

func TestUnidentifiableRepositoryIsRecordedNotFatal(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")

	deps := build(t, repo.Dir, env(t))

	// No remote and no GITHUB_REPOSITORY. Checks are simply off.
	if deps.RepoErr == nil {
		t.Error("RepoErr = nil for a repository with no remote")
	}
	if deps.Engine == nil {
		t.Error("Build gave up because it could not name the repository")
	}
}

func TestDryUsesTheRehearsalPublisher(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	repo.Write(".kiln.yaml", pipeline)
	e := env(t)
	e.Dry = true

	deps := build(t, repo.Dir, e)

	if !deps.Dry() {
		t.Error("Dry = false with KILN_DRY set")
	}
	if _, ok := deps.Engine.Publisher.(*publish.Dry); !ok {
		t.Errorf("publisher = %T, want *publish.Dry", deps.Engine.Publisher)
	}
	// A rehearsal builds nothing, so it has no plan to check (#374): it
	// prints the plan of a repository that has no Dockerfile yet.
	if deps.Engine.PlanCheck != nil {
		t.Errorf("a rehearsal checks the plan's paths (%T)", deps.Engine.PlanCheck)
	}
}

func TestForkUnknownIsUntrusted(t *testing.T) {
	// Without a token Kiln cannot tell a maintainer's branch from a
	// stranger's fork, and the permissive guess hands over credentials.
	if !ForkUnknown {
		t.Error("ForkUnknown must be true: unknown provenance is untrusted provenance")
	}
}

func TestResolvePullForkWithoutATokenAssumesFork(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	deps := build(t, repo.Dir, env(t))

	if !deps.ResolvePullFork(t.Context(), 7) {
		t.Error("a pull request that cannot be identified must be treated as a fork")
	}
}

// A box pinned to a non-GitHub remote still records where its source came
// from, so the provenance can name the repository a release is created from
// (ADR 0002). The pin, not the clone, names it (#236).
func TestANonGitHubRemoteStillNamesTheSource(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.RemoteURL = "https://gitlab.example.com/team/app.git"

	deps := build(t, repo.Dir, e)

	if deps.RepoErr == nil {
		t.Fatal("RepoErr = nil: a GitLab remote is not a GitHub repository, and checks must stay off")
	}
	if got, want := deps.RepoName(), "git+https://gitlab.example.com/team/app"; got != want {
		t.Errorf("RepoName() = %q, want %q", got, want)
	}
}

func TestAGitHubRemoteIsNamedByItsSlug(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.RemoteURL = "https://github.com/felixgeelhaar/glossa.git"

	deps := build(t, repo.Dir, e)

	if got, want := deps.RepoName(), "felixgeelhaar/glossa"; got != want {
		t.Errorf("RepoName() = %q, want %q", got, want)
	}
}

func TestALocalRemoteNamesNoSource(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.RemoteURL = "/srv/git/app.git"

	deps := build(t, repo.Dir, e)

	if got := deps.RepoName(); got != "" {
		t.Errorf("RepoName() = %q for a local path, want empty", got)
	}
}

// Every box reads its checkout at run start and can read a commit's
// pipeline; KILN_PIPELINE_FROM and --pipeline decide which runs follow a
// commit's (ADR 0005, ADR 0009).
func TestBuildWiresThePipelineSource(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	named := filepath.Join(t.TempDir(), "box.yaml")
	if err := os.WriteFile(named, []byte(pipeline), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		from string
		path string
		want engine.PipelineSource
	}{
		{"default: the watched ref", "", "", engine.PipelineFromWatchedRef},
		{"operator pins the checkout", "operator", "", engine.PipelineFromCheckout},
		{"commit opts in", "commit", "", engine.PipelineFromCommit},
		{"a named file pins it", "", named, engine.PipelineFromCheckout},
		{"a named file does not undo an opt-in", "commit", named, engine.PipelineFromCommit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := env(t)
			e.PipelineFrom = tc.from
			deps, err := Build(t.Context(), Options{Dir: repo.Dir, PipelinePath: tc.path, Env: &e, Log: obs.Discard()})
			if err != nil {
				t.Fatal(err)
			}
			if deps.Engine.PipelineFrom != tc.want {
				t.Errorf("PipelineFrom = %v, want %v", deps.Engine.PipelineFrom, tc.want)
			}
			if deps.Engine.CommitPipeline == nil || deps.Engine.Checkout == nil {
				t.Error("the engine cannot read the checkout at run start, or a commit's pipeline")
			}
			if deps.Engine.PlanCheck == nil {
				t.Error("the engine publishes without checking the whole plan first (#374)")
			}
		})
	}
}

// Boot claims the untrusted cache beside kiln's own, so runs without
// secrets have a cache of their own from the first run (#142).
func TestBuildClaimsTheUntrustedGoCache(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.GoCache = filepath.Join(t.TempDir(), "go-build")

	deps := build(t, repo.Dir, e)
	if deps.Env.GoCache == "" {
		t.Fatal("boot gave up the kiln cache")
	}
	if !gocache.Owned(gocache.UntrustedDir(deps.Env.GoCache)) {
		t.Error("the untrusted cache was not claimed")
	}
}

// The proof keys are the box's opt-in, never the pipeline's (#191, #208).
func TestBuildWiresTheOptedInProofKeys(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")

	cases := []struct {
		value            string
		tree, equivalent bool
	}{
		{"", false, false},
		{"tree", true, false},
		{"equivalent", false, true},
		{"tree,equivalent", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			e := env(t)
			e.ProofKey = tc.value
			deps := build(t, repo.Dir, e)
			if got := deps.Engine.TreeProofs != nil; got != tc.tree {
				t.Errorf("tree key wired = %v, want %v", got, tc.tree)
			}
			if got := deps.Engine.EquivalentProofs != nil; got != tc.equivalent {
				t.Errorf("equivalent key wired = %v, want %v", got, tc.equivalent)
			}
		})
	}
}

// #252: KILN_WARDEN_SIGNER is per process, so `kiln watch --repos` would sign
// every repository's source summaries with the one SSH key. Repositories
// whose gates sign with different keys cannot all be served that way, and
// one key vouching for every repository is not what a consumer pinning it
// for one of them agreed to. A fleet refuses the SSH signer; one box per
// repository (kiln box install) names each its own key.
func TestAFleetRefusesOneSSHKeyForEveryRepository(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	key := filepath.Join(t.TempDir(), "gate")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, out)
	}
	e := env(t)
	e.WardenSigner, e.WardenSSHKey = "ssh", key

	_, err := Build(t.Context(), Options{Dir: repo.Dir, Env: &e, Log: obs.Discard(), Fleet: true})
	if err == nil || !strings.Contains(err.Error(), "KILN_WARDEN_SIGNER") {
		t.Fatalf("Build = %v, want a refusal naming KILN_WARDEN_SIGNER", err)
	}
	// One repository, one box: the key is that repository's.
	if _, err := Build(t.Context(), Options{Dir: repo.Dir, Env: &e, Log: obs.Discard()}); err != nil {
		t.Errorf("a single-repository box refused its SSH signer: %v", err)
	}
	// A fleet with warden's own key is unchanged.
	e.WardenSigner, e.WardenSSHKey = "", ""
	if _, err := Build(t.Context(), Options{Dir: repo.Dir, Env: &e, Log: obs.Discard(), Fleet: true}); err != nil {
		t.Errorf("a fleet with warden's own key was refused: %v", err)
	}
}
