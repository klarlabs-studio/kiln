// Package boot wires a running Kiln out of the operator's environment.
//
// Four surfaces — CLI, MCP, kilnd and the webhook — all need the same object
// graph, and each one assembling it separately is how surfaces drift apart:
// one forgets to honour KILN_DRY, another builds a GitHub client where it
// should have built a Noop, and suddenly `kiln run` and `POST /v1/run` behave
// differently on the same commit. Assembling it once means that cannot happen.
package boot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/version"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/checks"
	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
	"go.klarlabs.de/kiln/internal/infrastructure/credstore"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcli"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
	"go.klarlabs.de/kiln/internal/infrastructure/gitguard"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/gocache"
	"go.klarlabs.de/kiln/internal/infrastructure/loadavg"
	"go.klarlabs.de/kiln/internal/infrastructure/lock"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/pipelinefile"
	"go.klarlabs.de/kiln/internal/infrastructure/procsweep"
	"go.klarlabs.de/kiln/internal/infrastructure/prove"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
	"go.klarlabs.de/kiln/internal/infrastructure/publish"
	"go.klarlabs.de/kiln/internal/infrastructure/refusal"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
	"go.klarlabs.de/kiln/internal/infrastructure/runnerid"
	"go.klarlabs.de/kiln/internal/infrastructure/service"
	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
	"go.klarlabs.de/kiln/internal/infrastructure/task"
	"go.klarlabs.de/kiln/internal/infrastructure/toolguard"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// Options are the per-invocation inputs boot cannot read from the environment.
type Options struct {
	// Dir is the repository. Empty means the process's working directory.
	Dir string
	// PipelinePath overrides the default `<Dir>/.kiln.yaml`.
	PipelinePath string
	// Output receives subprocess output. Nil keeps builds quiet, which is what
	// the MCP and HTTP surfaces want; the CLI passes os.Stderr.
	Output io.Writer
	// Fleet marks one repository of `kiln watch --repos`: only its own
	// KILN_REMOTE_URLS entry pins its remote, never the single settings.
	Fleet bool
	// Env overrides the process environment, for tests.
	Env *envconfig.Env
	// ReadOnly is a process that writes nothing of the box's own: a dry
	// run, doctor. It leaves a refusal record as it is (#351).
	ReadOnly bool
	// Log overrides the logger.
	Log ports.Logger
}

// Deps is the assembled graph.
type Deps struct {
	Env      envconfig.Env
	Dir      string
	Pipeline config.Pipeline
	// PipelineFound is false when the repository has no `.kiln.yaml`. That is
	// not an error — a library still gets proven — but a surface reporting a
	// publish plan needs to know why there isn't one.
	PipelineFound bool
	Repo          github.Repo
	// RepoErr records why the repository could not be identified. Checks are
	// simply off in that case.
	RepoErr error
	// Source is the remote as a provenance source URI (gitcli.SourceURI), for
	// a repository that is not on GitHub. Empty where Repo is known, or where
	// the remote is a local path.
	Source string

	Runner execx.Runner
	// GitRunner is Runner for git commands kiln itself runs against the
	// remote: it gives them, and only them, the box's GitHub token (#193).
	// Never handed to the prover or tasks: the gate runs repository and
	// dependency code, which must not hold a token.
	GitRunner execx.Runner
	// Remote is the watched remote, its URL pinned at boot: every trusted
	// decision about which commit a branch or tag names asks it (#220).
	Remote remoteref.Remote
	// Checkout are the filter drivers every checkout may run (#238).
	Checkout worktree.Filters
	Store    *store.File
	GitHub   *github.Client
	Checks   ports.Reporter
	Engine   *engine.Engine
	Log      ports.Logger

	// output is where subprocess output goes for requests built from this
	// graph. Unexported so surfaces read it through Output() rather than
	// setting it after the fact.
	output io.Writer
}

// Dry reports whether this process will only plan a publish.
func (d *Deps) Dry() bool { return d.Env.Dry }

// ChecksEnabled reports whether Kiln can post to GitHub Checks.
func (d *Deps) ChecksEnabled() bool { return d.GitHub != nil && d.GitHub.Enabled() }

// Build assembles everything.
//
// It fails only on things that make every command meaningless — an
// unreadable directory, a malformed `.kiln.yaml`. A missing token, an
// unidentifiable repository and an absent pipeline are all degradations that
// get recorded on Deps and reported by `kiln doctor`, because a developer
// running `kiln run` on a laptop should still be able to gate a commit.
func Build(ctx context.Context, opts Options) (*Deps, error) {
	env := envconfig.Load()
	if opts.Env != nil {
		env = *opts.Env
	}
	// Before the logger exists, and before anything is handed to a
	// subprocess. A KILN_COSIGN_KEY holding a PEM body would otherwise reach
	// the retry warnings, the publish error and the git-tracked run ledger
	// (#56); refusing it here means it never becomes data kiln holds.
	if err := env.Validate(); err != nil {
		return nil, err
	}
	// KILN_WARDEN_SIGNER is the process's, so a fleet would sign every
	// repository's source summary with one SSH key (#252): repositories whose
	// gates sign with different keys cannot all be served, and one key would
	// vouch for repositories its consumers never pinned it for. One box per
	// repository names each its own key.
	if opts.Fleet && strings.EqualFold(env.WardenSigner, "ssh") {
		return nil, errors.New("boot: KILN_WARDEN_SIGNER=ssh is per process, and kiln watch --repos would sign " +
			"every repository's source summaries with that one key; install one box per repository " +
			"(kiln box install), each with its own KILN_WARDEN_SSH_KEY, or leave KILN_WARDEN_SIGNER unset")
	}

	log := opts.Log
	if log == nil {
		log = obs.New(env.LogLevel)
	}

	dir, err := resolveDir(opts.Dir, env.Dir)
	if err != nil {
		return nil, err
	}

	// kiln's own binaries are pinned to the paths PATH gives them now, and
	// nothing is started while an untrusted run's record shows a binary
	// planted on PATH since: the first git below already runs with this
	// process's environment (#167).
	runner := execx.Resolve(toolNames(env)...)
	tools := toolguard.New(env.ToolGuardDir, runner.Resolved())
	tools.Log = log
	if tools.VendorTeams, err = toolguard.ParseVendorTeams(env.ToolGuardVendorTeams); err != nil {
		return nil, fmt.Errorf("boot: KILN_TOOLGUARD_VENDOR_TEAMS: %w", err)
	}
	if err := tools.Verify(ctx); err != nil {
		return nil, err
	}
	// The tools passed: a refusal of theirs on record has ended (#351).
	// Another guard's ends with the first trusted run its guards let start.
	refusalPath, err := refusal.PathFor(env.ToolGuardDir, dir)
	if err != nil {
		return nil, err
	}
	if !opts.ReadOnly {
		if err := refusal.EndIf(refusalPath, ports.RefusalTools.Kind); err != nil {
			log.Warn("could not end the box's refusal record", "err", err)
		}
	}
	// The docker engine a run can reach: the one kiln box install pinned in
	// the unit, never the current context, which a run can switch before
	// it forces a restart (#262).
	dockerEngine := containerguard.Pinned(os.Getenv)
	if !worktree.IsRepo(ctx, runner, dir) {
		return nil, fmt.Errorf("boot: %s is not a git repository — kiln builds commits, so it needs one", dir)
	}

	pipeline, found, err := loadPipeline(dir, opts.PipelinePath)
	if err != nil {
		return nil, err
	}

	// A token from the environment wins — CI sets one, and an operator
	// exporting GITHUB_TOKEN for one command means it. Otherwise the stored
	// one, so a schedule needs no credential in its unit file and no token in
	// plaintext next to it.
	//
	// Before deps is built, not after: Env is copied by value, and a token
	// added afterwards would reach the API client while ChecksEnabled() — and
	// therefore doctor, and the fork default — still read empty.
	// A GitHub App, when configured, is the credential: it is the explicit
	// choice for a box, and its tokens outlive no hour. Otherwise the
	// environment, then the stored token.
	app, err := githubApp(env)
	if err != nil {
		return nil, err
	}
	if app == nil && env.Token == "" {
		env.Token = storedToken(ctx, credstore.New(runner), log)
	}
	// Before deps is built, for the same reason as the token: Env is copied,
	// and the watcher wires its trimmer from deps.Env.GoCache.
	env.GoCache = claimGoCache(env.GoCache, dir, log)

	deps := &Deps{
		Env:           env,
		Dir:           dir,
		Pipeline:      pipeline,
		PipelineFound: found,
		Runner:        runner,
		Store:         store.NewFile(resolveDB(env.DB, dir)),
		Log:           log,
	}

	// The token runner is built before the repository is known: the pin
	// below picks it for an https URL, and buildClient needs the repository.
	deps.GitRunner = gitcred.WithToken(runner, gitToken(env, app))
	// Before anything hands a remote URL to git (#288 review).
	if err := refuseRemoteCredentials(ctx, runner, dir, pipeline.Watch.Remote, env, opts.Fleet); err != nil {
		return nil, err
	}
	deps.Remote = pinRemote(runner, deps.GitRunner, dir, pipeline.Watch.Remote, env, opts.Fleet)
	if deps.Remote.Err != nil {
		log.Warn("no remote URL pinned: push and tag claims are refused and :latest does not move",
			"remote", deps.Remote.Name, "err", deps.Remote.Err)
	}
	deps.Repo, deps.Source, deps.RepoErr = operatorRepository(deps.Remote, env, opts.Fleet)
	if deps.RepoErr != nil {
		log.Warn("no github repository: checks are off and every pull request is treated as a fork",
			"err", deps.RepoErr)
	}
	deps.GitHub = buildClient(env, deps.Repo, app, log)
	if deps.Checkout, err = checkoutFilters(env, runner, deps.Remote); err != nil {
		return nil, err
	}
	// A checkout of an LFS commit without git-lfs builds pointers: said.
	deps.Checkout.Log = log
	notes := provenance.NewNotes(deps.GitRunner)
	// The remote's note for a commit is adopted from the pinned URL, with
	// kiln's own token, before a skip reads the box's (#384). No pin, no
	// adoption: the skip is refused, saying so.
	if deps.Remote.Err == nil {
		notes.PinnedURL = deps.Remote.URL
	}
	deps.Checks = buildReporter(deps.GitHub, log)
	// A trusted run its guards refuse says so on its commit (#351).
	// A box that cannot post records the refusal and tells no commit, so a
	// box that gets a token later tells them.
	refusals := &refusal.Notice{Path: refusalPath, Log: log}
	if deps.ChecksEnabled() {
		refusals.Checks = deps.Checks
	}

	// One warden binding serves both roles: deciding whether a re-prove can be
	// skipped, and carrying warden's verdict onto the artifact.
	wardenProvenance := provenance.NewWarden(runner, env.Warden, env.TrustedKeys)
	// The source summary names the repository by the pinned URL, never the
	// clone's (#242, #220).
	wardenProvenance.RemoteURL = deps.Remote.URL
	wardenProvenance.Canonical = CanonicalRemoteURL
	wardenProvenance.Signer, wardenProvenance.SSHKey = env.WardenSigner, env.WardenSSHKey
	wardenProvenance.Log = log
	// The commit key's skip and the source summary take them too, from a
	// warden that does (warden#510, #330).
	wardenProvenance.RetiredKeys = env.RetiredKeys

	prover := buildProver(env, runner)
	prover.Filters = deps.Checkout
	gitGuard := &gitguard.Guard{StateDir: env.GitGuardDir}
	deps.Engine = engine.New(engine.Engine{
		Prover:           prover,
		Publisher:        buildPublisher(env, runner, log, deps.Remote, deps.Checkout),
		ReleasePublisher: buildReleasePublisher(ctx, env, runner, deps.GitHub, log, deps.Checkout),
		KilnVersion:      version.Version,
		ToolVersions:     toolVersions(ctx, runner, env),
		PhaseTimeout:     env.PhaseTimeout,
		// A gate that fails on an oversubscribed machine is retried, not
		// held against the commit (ports.ErrOversubscribed).
		Load:             loadavg.System{},
		OversubscribedAt: env.OversubscribedLoad,
		// What the gate's own process tree used, so a gate that loads the
		// machine by itself is told apart from one that ran beside other
		// work (#211).
		GateCPU:        loadavg.Children{},
		Provenance:     wardenProvenance,
		SourceAttester: wardenProvenance,
		// A passing gate counts once its note is on the remote: warden exits 0
		// when its notes push fails, and never posts its status then (#79).
		Notes: notes,
		// Kiln publishes the note itself when warden's push, which holds no
		// kiln token, fails (#193), and republishes one whose push failed
		// without running its gate again (#188).
		Republisher: notes,
		Adopter:     notes,
		// After a passing gate in a repository that turns warden's status
		// on, what the forge shows for it is recorded on the run and
		// counted: it never changes the verdict (#343, warden ADR 0015).
		StatusConfig: notes,
		Statuses:     commitStatuses(deps.GitHub),
		// A republished note gets warden's own status where warden posts
		// one, from a warden that can post it for an existing note, against
		// the pinned remote (#200, warden ADR 0015).
		StatusPublisher: wardenProvenance,
		// What the forge shows for that status is read under the context
		// warden posted it under: the default branch tip's, asked of the
		// pinned remote, never the commit's own (#200, ADR 0015 §2.6).
		DefaultBranchStatus: provenance.DefaultBranchStatus{Runner: runner, Remote: deps.Remote},
		// Every note kiln publishes or accepts is verified as that exact
		// object first (#206, #210).
		NoteVerifier: wardenProvenance,
		// A plan that builds from a delivered statement has it checked by
		// kiln itself, no warden program (ADR 0022).
		Statements: &provenance.Statement{
			Runner: runner, TrustedKeys: env.TrustedKeys, RetiredKeys: env.RetiredKeys, Minimum: env.StatementRequire,
			// The box's own remote, as the operator configured it: the
			// repository every statement must name.
			Repository: deps.Remote.URL, RepositoryFrom: deps.Remote.From,
		},
		StatementWait: env.StatementWait,
		Tasks:         buildTasks(env, runner),
		// What a commit changed since its task's last pass, for a task
		// with paths (#400).
		Changes:   gitcli.New(runner),
		Worktrees: &worktree.Trees{Runner: runner, Filters: deps.Checkout},
		// A run without secrets is watched for git configuration it plants
		// in the shared clone or the user's config; a trusted run refuses
		// to start on any it left (#141). Its records are where the box's
		// settings say (KILN_GITGUARD_DIR), so a test's are its own (#263).
		GitGuard: gitGuard,
		// What such a run leaves running outside its process group is
		// stopped before the guards compare (#237): on a macOS box with its
		// own user. A box as the operator says it cannot; Linux has Landlock.
		// Every trusted start also sweeps without a record, which a run can
		// delete: observing (logging) unless the unit says to end.
		Sweeper: procsweep.ForThisBox(procsweep.Box{
			Shared: env.SharedUser, EngineHost: dockerEngine.Host, EngineUnresolved: dockerEngine.Unresolved,
			Unrecorded: procsweep.ParseUnrecorded(env.SweepUnrecorded), Note: log.Warn,
		}),
		// The same runs are watched for a binary planted on PATH, which a
		// trusted run would execute with its secrets (#167).
		ToolGuard: tools,
		Refusals:  refusals,
		// A container such a run left on the box's docker engine is out of
		// the sweep's reach: trusted runs wait while one can write what
		// they read (#262).
		// What crashed publishes left on the engine goes before the guard
		// compares, while the run holds the publish lock (ADR 0017).
		Builders: publish.Builders{Runner: runner, Docker: "docker", Log: log},
		// Every image's Dockerfile and context are checked in the commit's
		// tree before the first is published (#374).
		PlanCheck: planCheck(env, runner),
		// A tag's release that stopped halfway is completed without moving
		// what it published with its proof (#374).
		Release: releaseCheck(env, runner),
		Containers: &containerguard.Guard{Runner: runner, Engine: dockerEngine, Paths: func() []string {
			return watchedOutsideTheClone(gitGuard, tools)
		}},
		Proposer: github.NewProposer(deps.GitHub),
		// The tree key measures a push from the forge's record of it, not
		// from the ledger in the clone (#279).
		Pushes:   pushHistory(deps.GitHub),
		KeepRoot: filepath.Dir(deps.Store.Path()),
		Services: service.New(runner, log),
		Checks:   deps.Checks,
		Store:    deps.Store,
		Log:      log,
	})
	if env.TreeProofs() {
		// Opt-in, per box, never per pipeline (#191, warden ADR 0010).
		// Each verify is pinned to the watched branch as the pinned remote
		// names it, never the clone's refs (#269).
		tree := buildTreeProofs(env, runner, prover, deps.Remote)
		tree.RetiredKeys, tree.Warn = env.RetiredKeys, func(msg string) { log.Warn(msg) }
		deps.Engine.TreeProofs = tree
		log.Info("KILN_PROOF_KEY=tree: a trusted proof of an identical tree, policy, toolchain and runner "+
			"stands in for the gate", "trusted_keys", len(env.TrustedKeys), "retired_keys", len(env.RetiredKeys))
	}
	if env.EquivalentProofs() {
		// Opt-in, per box, never per pipeline (#208, ADR 0016). The base
		// parent is placed on the watched branch as the pinned remote names
		// it, never the clone (#220).
		equivalent := provenance.NewEquivalent(runner, env.Warden, env.TrustedKeys, deps.Remote)
		equivalent.RetiredKeys, equivalent.Warn = env.RetiredKeys, func(msg string) { log.Warn(msg) }
		deps.Engine.EquivalentProofs = equivalent
		log.Info("KILN_PROOF_KEY=equivalent: a trusted proof of a merge result stands in for the gate "+
			"of the update-branch commit with the same tree and parents", "trusted_keys", len(env.TrustedKeys),
			"retired_keys", len(env.RetiredKeys))
	}
	if env.SameTreeDry() {
		// ADR 0021, counted dry before it skips anything: each trusted push
		// to the watched branch that runs its gate records whether its
		// same-tree parent's proof would have stood in. KILN_SAME_TREE=off
		// turns the count off; nothing turns the reuse on yet.
		deps.Engine.SameTree = provenance.NewSameTree(runner, env.Warden, env.TrustedKeys)
	}
	switch env.ReattestedMode() {
	case envconfig.ReattestedCompare:
		// A trusted push's full gate runs as always; a re-attested note on
		// the remote is judged beside it and recorded, never decisive.
		deps.Engine.ReattestedCompare = true
		log.Info("KILN_REATTESTED=compare: a re-attested note is judged beside each full gate of the watched branch, never instead of it")
	case envconfig.ReattestedAccept:
		deps.Engine.ReattestedCompare, deps.Engine.ReattestedAccept = true, true
		log.Info("KILN_REATTESTED=accept: a verified re-attested note stands in for the gate of the watched branch while it is green; any doubt runs the gate")
	}
	// compare asks the forge as accept does, so its record says what accept
	// would do.
	deps.Engine.Forge = reattestForge(env.ReattestedMode(), env.GitHubAppID, deps.GitHub, runner)
	wirePipelineSource(deps.Engine, env, runner, deps.Remote, opts.PipelinePath, log, deps.Dir)

	// The engine does not know about Options.Output; surfaces attach it per
	// request. Recording it here keeps the plumbing in one place.
	deps.output = opts.Output

	return deps, nil
}

// wirePipelineSource decides which runs follow their own commit's
// pipeline (ADR 0005, ADR 0009). Every engine reads the box checkout when a
// run starts, not when this process did (#218). A pipeline the operator
// named with --pipeline pins every run to that file, unless the box opted
// in to commit pipelines outright.
func wirePipelineSource(
	eng *engine.Engine, env envconfig.Env, runner execx.Runner, remote remoteref.Remote,
	named string, log ports.Logger, dir string,
) {
	eng.Checkout = pipelinefile.Checkout{Runner: runner, Path: named, Remote: remote}
	eng.CommitPipeline = pipelinefile.AtCommit{Runner: runner}
	switch {
	case env.PipelineFromCommit():
		// Said at every boot: from here on a commit that is not from a
		// fork chooses its own routing, services, tasks and publish
		// targets, under this box's credentials (ADR 0005).
		eng.PipelineFrom = engine.PipelineFromCommit
		log.Warn("KILN_PIPELINE_FROM=commit: runs follow the .kiln.yaml of the commit being built, "+
			"not this checkout; forks still get this checkout's",
			"dir", dir, "adr", "docs/adr/0005-the-box-checkout-authors-the-pipeline.md")
	case env.PipelineFromOperator() || named != "":
		eng.PipelineFrom = engine.PipelineFromCheckout
	default:
		eng.PipelineFrom = engine.PipelineFromWatchedRef
	}
}

// gitToken is the box's GitHub token for kiln's own git (#193): a GitHub App
// installation token, renewed as it nears its hour, or the stored or
// exported token. Empty when the box holds neither.
func gitToken(env envconfig.Env, app *github.AppTokens) func(context.Context) (string, error) {
	if app != nil {
		return app.Token
	}
	token := env.Token
	return func(context.Context) (string, error) { return token, nil }
}

// Output is where subprocess output should be streamed for requests built
// from this graph.
func (d *Deps) Output() io.Writer { return d.output }

func resolveDir(optDir, envDir string) (string, error) {
	dir := optDir
	if dir == "" {
		dir = envDir
	}
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("boot: no directory given and the working directory is unreadable: %w", err)
		}
		dir = cwd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("boot: resolve %s: %w", dir, err)
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return "", fmt.Errorf("boot: %s is not a directory", abs)
	}
	return abs, nil
}

// resolveDB keeps a relative KILN_DB inside the repository. Otherwise a cron
// entry whose working directory differs from the checkout would silently keep
// a second, always-empty ledger and rebuild everything on every tick.
func resolveDB(db, dir string) string {
	if db == "" {
		db = envconfig.DefaultDB
	}
	if filepath.IsAbs(db) {
		return db
	}
	return filepath.Join(dir, db)
}

func loadPipeline(dir, explicit string) (config.Pipeline, bool, error) {
	if explicit != "" {
		// An explicitly named pipeline that does not exist is a mistake worth
		// stopping for; a missing default one is not.
		p, err := pipelinefile.LoadFile(explicit)
		if err != nil {
			return config.Pipeline{}, false, err
		}
		return p, true, nil
	}

	p, err := pipelinefile.LoadDir(dir)
	switch {
	case errors.Is(err, config.ErrNotFound):
		return p, false, nil
	case err != nil:
		return config.Pipeline{}, false, err
	default:
		return p, true, nil
	}
}

func buildClient(env envconfig.Env, repo github.Repo, app *github.AppTokens, log ports.Logger) *github.Client {
	if !repo.Valid() || (app == nil && env.Token == "") {
		return nil
	}
	c := github.NewClient(env.Token, repo, log)
	if app != nil {
		app.Repo = repo
		c.Tokens = app
	}
	return c
}

// commitStatuses is the forge's statuses, or nil without a forge: then a
// repository that turns warden's status on records it as unknown.
func commitStatuses(gh *github.Client) ports.CommitStatuses {
	if gh == nil || !gh.Enabled() {
		return nil
	}
	return gh
}

// pushHistory is the forge's record of pushes, or nil when there is no
// forge to ask: never a typed nil the engine would call.
func pushHistory(gh *github.Client) ports.PushHistory {
	if gh == nil || !gh.Enabled() {
		return nil
	}
	return gh
}

// githubApp builds the GitHub App token source, or nil when none is
// configured. A key that cannot be read stops the boot: falling back to no
// credential would leave a box that looks configured and posts nothing.
func githubApp(env envconfig.Env) (*github.AppTokens, error) {
	if !env.GitHubApp() {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Clean(env.GitHubAppKeyFile))
	if err != nil {
		return nil, fmt.Errorf("KILN_GITHUB_APP_KEY_FILE: %w", err)
	}
	key, err := github.ParseAppKey(data)
	if err != nil {
		return nil, fmt.Errorf("KILN_GITHUB_APP_KEY_FILE %s: %w", env.GitHubAppKeyFile, err)
	}
	return &github.AppTokens{
		AppID:          env.GitHubAppID,
		InstallationID: env.GitHubAppInstallationID,
		Key:            key,
	}, nil
}

func buildReporter(c *github.Client, log ports.Logger) ports.Reporter {
	if c == nil || !c.Enabled() {
		// No token: gate the commit, print the result, tell nobody. Failing
		// here would make a laptop run impossible.
		return ports.NoopReporter{}
	}
	return checks.NewGitHub(c, log)
}

// buildPublisher honours KILN_DRY. The dry publisher is a rehearsal that
// reports a placeholder digest and Signed=false, so nothing downstream can
// mistake it for a real artifact.
func buildPublisher(
	env envconfig.Env, runner execx.Runner, log ports.Logger, remote remoteref.Remote, filters worktree.Filters,
) ports.Publisher {
	if env.Dry {
		return publish.NewDry(log)
	}
	d := publish.NewDocker(runner, log)
	d.Tips = remote
	d.Filters = filters
	d.SigningKey = env.CosignKey
	if keys := repositoryKey(env, runner); keys != nil {
		// A key encrypted to a classic recipient still signs, and every
		// publish says so (#272).
		keys.Warn = func(format string, args ...any) { log.Warn(fmt.Sprintf(format, args...)) }
		d.SigningKey, d.Keys = "", keys
	}
	d.SigningConfig = env.CosignSigningConfig
	d.TrustedRoot = env.CosignTrustedRoot
	// Only consulted when an artifact sets sbom: true, so a box without nox
	// publishes exactly as it did before.
	d.Nox = env.Nox
	d.PublishLock = lock.NewPublishLock(slotDir(env))
	d.BuildKitImage = env.BuildKitImage
	// Each new image is verified once with the box's public key, so a
	// key pair that does not match shows in the first release (#374).
	d.Proof = releaseProof(env, runner)
	return d
}

// releaseProof is how the box proves what it published (#374): with the
// repository key's committed public half when it signs with one (pinned by
// KILN_SIGNING_KEY_FINGERPRINT), otherwise with KILN_COSIGN_PUBLIC_KEY.
// Neither is derived from the private key: a key file would need its
// password, a k8s:// key its secret. Nil on a dry run.
func releaseProof(env envconfig.Env, runner execx.Runner) *publish.Release {
	if env.Dry {
		return nil
	}
	g := &publish.Release{
		Runner: runner, Docker: "docker", Cosign: "cosign", TrustedRoot: env.CosignTrustedRoot,
		SigningKey: env.CosignKey, Key: publish.ProofKey{File: env.CosignPublicKey},
	}
	if path, err := signingkey.ParseKeyRef(env.CosignKey); err == nil && signingkey.IsSopsRef(env.CosignKey) {
		fps, _ := signingkey.ParseFingerprints(env.SigningKeyFingerprint)
		g.Key = publish.ProofKey{CommitPath: signingkey.PublicPath(path), Fingerprints: fps}
	}
	return g
}

// releaseCheck is releaseProof as the engine's port, nil on a dry run.
func releaseCheck(env envconfig.Env, runner execx.Runner) ports.ReleaseCheck {
	if g := releaseProof(env, runner); g != nil {
		return g
	}
	return nil
}

// repositoryKey is the repository signing key a sops:// KILN_COSIGN_KEY names,
// or nil. Build has already refused a reference that does not parse or lacks
// its identity (envconfig.Validate). For a caller that skipped it, nil leaves
// the sops:// value as cosign's --key, which cosign cannot open: the publish
// fails rather than falling back to keyless or any other key.
func repositoryKey(env envconfig.Env, runner execx.Runner) *signingkey.Source {
	if !signingkey.IsSopsRef(env.CosignKey) {
		return nil
	}
	path, err1 := signingkey.ParseKeyRef(env.CosignKey)
	account, err2 := signingkey.ParseIdentityRef(env.SigningIdentity)
	// Unparsed or unset pins leave Fingerprints empty, which refuses every
	// key rather than accepting any.
	fps, _ := signingkey.ParseFingerprints(env.SigningKeyFingerprint)
	if err1 != nil || err2 != nil {
		return nil
	}
	return &signingkey.Source{
		Runner:       runner,
		Path:         path,
		Identity:     &signingkey.Keychain{Runner: runner, Account: account},
		Fingerprints: fps,
	}
}

func buildProver(env envconfig.Env, runner execx.Runner) *prove.Warden {
	p := prove.NewWarden(runner, env.Warden, env.Nox)
	p.GoCache = env.GoCache
	return p
}

// buildTreeProofs binds the tree key to the box: its warden, its pinned
// keys, and a runner identity over the environment the prover gives a gate,
// so the identity describes exactly what the gate runs with.
func buildTreeProofs(env envconfig.Env, runner execx.Runner, prover *prove.Warden, remote remoteref.Remote) *provenance.Tree {
	return provenance.NewTree(runner, env.Warden, env.TrustedKeys, runnerid.Identity{
		KilnVersion: version.Version,
		Platform:    runtime.GOOS + "/" + runtime.GOARCH,
		Warden:      env.Warden,
		Nox:         env.Nox,
		Tools:       runnerid.DefaultTools,
		Environ:     prover.RunnerEnviron,
		LookPath:    runner.LookPath,
	}, remote)
}

func buildTasks(env envconfig.Env, runner execx.Runner) *task.Runner {
	t := task.New(runner)
	t.GoCache = env.GoCache
	return t
}

// claimGoCache makes dir kiln's, or returns "" when kiln should manage no Go
// cache at all.
//
// Never fatal. A directory that cannot be created, or one that already holds
// somebody else's files, costs the box its bounded cache — children inherit
// GOCACHE as they did before this existed — and a warning says why. Refusing
// to boot would stop the gate over a disk-hygiene setting.
//
// base is KILN_GOCACHE (or its default). The box's own cache lives under it
// (gocache.BoxDir), so boxes never share one (#142); base itself is claimed
// too, so the trimmer may sweep what the shared cache left behind.
func claimGoCache(base, clone string, log ports.Logger) string {
	if base == "" {
		return ""
	}
	if err := gocache.Claim(base); err != nil {
		log.Warn("not using a kiln go build cache; builds inherit GOCACHE", "dir", base, "err", err)
		return ""
	}
	dir := gocache.BoxDir(base, clone)
	// Both or neither: runs without secrets must never fall back to the
	// cache trusted builds use (#142).
	for _, d := range []string{dir, gocache.UntrustedDir(dir)} {
		if err := gocache.Claim(d); err != nil {
			log.Warn("not using a kiln go build cache; builds inherit GOCACHE", "dir", d, "err", err)
			return ""
		}
	}
	return dir
}

// buildReleasePublisher wires the binary-release path.
//
// KILN_DRY still runs goreleaser — a rehearsal that skipped the cross-compile
// would rehearse nothing — but withholds the upload, so the dry publisher is
// not substituted here the way it is for images.
func buildReleasePublisher(
	ctx context.Context, env envconfig.Env, runner execx.Runner, gh *github.Client, log ports.Logger, filters worktree.Filters,
) ports.Publisher {
	_ = ctx
	g := publish.NewGoreleaser(runner, log, env.Token, env.Dry)
	g.Filters = filters
	g.PublishLock = lock.NewPublishLock(slotDir(env))
	g.BuildKitImage = env.BuildKitImage
	if gh != nil && gh.Tokens != nil {
		g.Tokens = gh.Tokens.Token
	}
	g.SigningKey = env.CosignKey
	if signingkey.IsSopsRef(env.CosignKey) {
		// Never handed to goreleaser (ADR 0012, S7): the release refuses.
		g.SigningKey, g.RepositoryKey = "", true
	}
	g.SigningConfig = env.CosignSigningConfig
	g.TrustedRoot = env.CosignTrustedRoot
	g.GoCache = env.GoCache
	if env.Goreleaser != "" {
		g.Binary = env.Goreleaser
	}
	if gh != nil && gh.Enabled() {
		g.Uploader = releaseUploader{gh}
	}
	return g
}

// releaseUploader adapts the forge client to the narrow interface the release
// publisher needs, so that package keeps no dependency on the client.
type releaseUploader struct{ c *github.Client }

func (u releaseUploader) UploadReleaseAssetByTag(ctx context.Context, tag, name string, body []byte) error {
	rel, err := u.c.ReleaseByTag(ctx, tag)
	if err != nil {
		return err
	}
	return u.c.UploadReleaseAsset(ctx, rel, name, body)
}

// toolNames are the binaries kiln starts, by the names it starts them.
func toolNames(env envconfig.Env) []string {
	names := []string{
		"git", "sh", "go", "docker", "cosign",
		env.Warden, env.Nox, env.Goreleaser,
		// Not security or secret-tool: credstore runs them by their fixed
		// system paths, never by a name PATH resolves (#230).
	}
	if env.AllowsLFS() {
		// Pinned and watched like the rest: it runs in every checkout.
		names = append(names, "git-lfs")
	}
	return names
}

// planCheck checks a publish's plan before anything is published (#374);
// a rehearsal (KILN_DRY) builds nothing and checks nothing.
func planCheck(env envconfig.Env, runner execx.Runner) ports.PlanCheck {
	if env.Dry {
		return nil
	}
	return publish.PlanCheck{Runner: runner}
}

// checkoutFilters are the filter drivers a checkout runs (#238): none, or
// with KILN_GIT_FILTERS=lfs the git-lfs pinned now, asking the pinned remote.
// A box that allows LFS and has no git-lfs refuses to boot: its builds would
// otherwise fail at the first LFS path, or build pointer files.
func checkoutFilters(env envconfig.Env, runner execx.Runner, remote remoteref.Remote) (worktree.Filters, error) {
	if !env.AllowsLFS() {
		return worktree.Filters{}, nil
	}
	path, err := runner.LookPath("git-lfs")
	if err != nil || !filepath.IsAbs(path) {
		return worktree.Filters{}, fmt.Errorf("boot: KILN_GIT_FILTERS=lfs, but git-lfs is not installed: %w", err)
	}
	return worktree.Filters{LFS: path, RemoteURL: remote.URL}, nil
}

// toolVersions records what the gate and the builders are, for the provenance
// predicate.
//
// Best-effort by design: a tool whose version cannot be read is simply absent
// from the record. Guessing would put a false claim inside something signed,
// which is worse than an incomplete one.
func toolVersions(ctx context.Context, runner execx.Runner, env envconfig.Env) map[string]string {
	probes := map[string][]string{
		env.Warden: {"version"},
		"cosign":   {"version", "--json"},
	}
	out := make(map[string]string, len(probes))
	for bin, args := range probes {
		res, err := runner.Run(ctx, execx.Cmd{Name: bin, Args: args})
		if err != nil {
			continue
		}
		if v := firstVersionToken(res.Output()); v != "" {
			out[bin] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// firstVersionToken pulls a version out of a tool's banner. Tools disagree
// wildly on format, so this takes the first token that looks like one and
// gives up otherwise rather than recording a line of ASCII art.
func firstVersionToken(s string) string {
	for _, field := range strings.Fields(s) {
		trimmed := strings.TrimPrefix(field, "v")
		if trimmed == "" {
			continue
		}
		if trimmed[0] >= '0' && trimmed[0] <= '9' && strings.Contains(trimmed, ".") {
			return trimmed
		}
	}
	return ""
}

// ForkUnknown is the fork status to assume when GitHub cannot be asked.
//
// True, always. Without a token Kiln cannot distinguish a maintainer's branch
// from a stranger's fork, and the permissive guess hands a stranger the
// operator's registry credentials. The conservative guess only costs a
// re-prove.
const ForkUnknown = true

// ResolvePullFork answers "is this pull request from a fork" as well as the
// available credentials allow.
func (d *Deps) ResolvePullFork(ctx context.Context, number int) bool {
	if d.GitHub == nil || !d.GitHub.Enabled() {
		d.Log.Warn("no github token: treating pull request as a fork",
			"pr", number, "effect", "no secrets, no publish, no provenance skip")
		return ForkUnknown
	}
	pull, err := d.GitHub.LookupPull(ctx, number)
	if err != nil {
		d.Log.Warn("could not look up pull request: treating it as a fork", "pr", number, "err", err)
		return ForkUnknown
	}
	return pull.Fork
}

// tokenSource is the credential store as storedToken uses it.
type tokenSource interface {
	Get(ctx context.Context) (string, credstore.Kind, error)
}

// storedToken returns the stored GitHub token, or "" when there is none.
//
// Nothing stored is quiet: plenty of runs need no token. Anything else is
// a token that exists and cannot be read — a keychain refusing an upgraded
// binary, or one waiting on a dialog — and the store's message names the
// remedy. Dropping it, as this once did, left a box reporting "no github
// token" and treating every pull request as a fork, with the reason lost.
func storedToken(ctx context.Context, src tokenSource, log ports.Logger) string {
	token, kind, err := src.Get(ctx)
	switch {
	case err == nil:
		log.Debug("using the stored github token", "from", string(kind))
		return token
	case errors.Is(err, credstore.ErrNotFound):
		return ""
	default:
		log.Warn("the stored github token could not be read", "err", err)
		return ""
	}
}

// RepoName names the repository for a run record and its provenance: the
// GitHub owner/name where known, otherwise the remote's source URI, otherwise
// "". A box on GitLab or a self-hosted server used to record nothing here, so
// its provenance named no repository and no release could be created from it.
func (d *Deps) RepoName() string {
	if d.RepoErr == nil {
		return d.Repo.String()
	}
	return d.Source
}

// watchedOutsideTheClone are the paths the box's guards and sweep keep that
// no one clone holds: the user's git configuration, the PATH directories the
// box user can write, and kiln's records (#262).
func watchedOutsideTheClone(git *gitguard.Guard, tools *toolguard.Guard) []string {
	paths := append(git.Paths(), tools.Paths()...)
	// The sweep's records, and the guards' wherever their settings leave
	// them by default.
	if base, err := os.UserCacheDir(); err == nil {
		paths = append(paths, filepath.Join(base, "kiln"))
	}
	return paths
}

// forgeAppID is the box's GitHub App id as a number, 0 when it is none: a
// client id names no App the forge's check runs can be filtered by.
func forgeAppID(id string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// reattestForge is the forge a re-attested note is judged by, as this box's
// own App: one read of the merge's parent and the branch's head. Nil when
// re-attested notes are off, or no App with a numeric id is configured.
func reattestForge(mode envconfig.ReattestedMode, appID string, gh *github.Client, runner execx.Runner) ports.ForgeGate {
	id := forgeAppID(appID)
	if mode == envconfig.ReattestedOff || id == 0 || gh == nil || !gh.Enabled() {
		return nil
	}
	return &checks.ParentGate{Client: gh, AppID: id, Runner: runner}
}
