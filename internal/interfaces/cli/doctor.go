package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
	"go.klarlabs.de/kiln/internal/infrastructure/sshkey"

	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitobj"
	"go.klarlabs.de/kiln/internal/infrastructure/policyfile"
	"go.klarlabs.de/kiln/internal/infrastructure/publish"
	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/task"
	"go.klarlabs.de/kiln/internal/infrastructure/updatecheck"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
	"go.klarlabs.de/kiln/internal/version"
)

// runDoctor validates without executing.
//
// The point of doctor is that it is safe: it runs no gate, builds no image and
// pushes nothing (its one push is a dry run), so an operator can run it on a production box at any time.
// Everything it reports is something that would otherwise be discovered
// halfway through a real run, when a worktree is already checked out and a
// registry is already half-written.
func runDoctor(ctx context.Context, args []string, io IO) error {
	fs := newFlagSet("doctor", io)
	dir := fs.String("dir", "", "repository directory")
	pipelinePath := fs.String("pipeline", "", "pipeline file (default <dir>/.kiln.yaml)")
	sha := fs.String("sha", "HEAD", "commit to plan tags for")
	ref := fs.String("ref", "refs/heads/main", "ref to plan tags for")
	// A pipeline is reviewed on machines that will never build anything — a
	// linter job, a reviewer's laptop. Checking the schema there should not
	// require installing docker, cosign and nox first.
	configOnly := fs.Bool("config-only", false, "validate the pipeline and tag plan; skip toolchain and credentials")
	policyPath := fs.String("policy", "", "validate a verification policy instead, and print what it would require")
	asJSON := fs.Bool("json", false, "emit the report and update status as JSON")
	if err := fs.Parse(args); err != nil {
		return wrapExit(ExitUsage, err)
	}

	output := io
	var findings strings.Builder
	if *asJSON {
		io.Out = &findings
	}
	defer func() {
		update := output.releaseStatus(ctx, version.Build().Version)
		if *asJSON {
			_ = json.NewEncoder(output.Out).Encode(struct {
				Report string             `json:"report"`
				Update updatecheck.Result `json:"update"`
			}{findings.String(), update})
		} else {
			output.printUpdate(update)
		}
	}()

	// A verification policy is checked on machines that have no pipeline at
	// all — a consumer's repository, where kiln verifies artifacts somebody
	// else built. Requiring a .kiln.yaml to sit beside it would make the
	// policy unreviewable exactly where it matters most.
	if *policyPath != "" {
		return checkPolicy(io, *policyPath)
	}

	// Doctor writes nothing of the box's: a refusal record stays as it is.
	opts := boot.Options{Dir: *dir, PipelinePath: *pipelinePath, ReadOnly: true}
	deps, err := boot.Build(ctx, opts)
	if err != nil {
		printRefusal(io, opts, err)
		return wrapExit(ExitConfig, err)
	}
	printRecordedRefusal(io, opts)

	report := doctorReport{configOnly: *configOnly}
	report.collect(ctx, deps, *sha, *ref)
	io.print(report.String())

	if report.fatal {
		return failWith(ExitConfig, "doctor found %d problem(s)", report.problems)
	}
	return nil
}

// doctorReport accumulates findings so the output is one coherent document
// rather than a stream of interleaved lines.
type doctorReport struct {
	b strings.Builder
	// configOnly suppresses the toolchain and credential sections.
	configOnly bool
	problems   int
	fatal      bool
	// box is this checkout's installed unit as doctor read it once, for
	// every check that needs the box's own settings (boxSettings).
	box *boxView
}

func (r *doctorReport) ok(format string, args ...any) {
	fmt.Fprintf(&r.b, "  ok    %s\n", fmt.Sprintf(format, args...))
}

// warn is for a degradation the operator may have chosen deliberately: no
// token on a laptop, no trusted keys on a box that never skips.
func (r *doctorReport) warn(format string, args ...any) {
	fmt.Fprintf(&r.b, "  warn  %s\n", fmt.Sprintf(format, args...))
}

// note is for something kiln could not establish either way. It is not a
// warning: reporting an unknown as a problem is how a doctor teaches people to
// skim past its output.
func (r *doctorReport) note(format string, args ...any) {
	fmt.Fprintf(&r.b, "  ?     %s\n", fmt.Sprintf(format, args...))
}

// fail is for something that will break a real run.
func (r *doctorReport) fail(format string, args ...any) {
	fmt.Fprintf(&r.b, "  FAIL  %s\n", fmt.Sprintf(format, args...))
	r.problems++
	r.fatal = true
}

func (r *doctorReport) section(name string) { fmt.Fprintf(&r.b, "\n%s\n", name) }

func (r *doctorReport) String() string { return r.b.String() }

func (r *doctorReport) collect(ctx context.Context, deps *boot.Deps, sha, ref string) {
	r.section("repository")
	r.ok("directory %s", deps.Dir)
	if deps.RepoErr != nil {
		r.warn("github repository unknown (%v): checks are off and every PR is a fork", deps.RepoErr)
		if deps.Source != "" {
			r.ok("source repository %s: provenance names it", deps.Source)
		} else {
			r.warn("no source repository: no operator setting names one, or the pinned URL is a local " +
				"path, so provenance names no repository and a release cannot be created from it; " +
				"kiln box install records KILN_REMOTE_URL")
		}
	} else {
		r.ok("github repository %s", deps.Repo)
	}
	r.checkRemotePin(ctx, deps)
	r.checkSummarySigner(ctx, deps)
	r.checkPinnedKeys(ctx, deps)
	r.checkGitFilters(ctx, deps)
	r.ok("run ledger %s", deps.Store.Path())

	r.section("pipeline")
	r.checkGate(ctx, deps, sha)
	r.checkStatement(deps)
	if deps.Store != nil && deps.Engine != nil {
		r.checkGateLoad(deps.Store, deps.Engine.Inputs(deps.Pipeline), time.Now())
	}
	r.checkPipeline(deps)
	if !r.configOnly && deps.Engine != nil && deps.Engine.CommitPipeline != nil {
		// It asks the remote: not for a review on a machine that builds nothing.
		if box, ok := deps.Engine.Checkout.(lagChecker); ok {
			r.checkCheckoutLag(ctx, deps.Dir, box, deps.Engine.CommitPipeline)
		}
	}

	if !r.configOnly {
		r.section("toolchain")
		r.checkToolchain(ctx, deps)

		r.section("credentials")
		r.checkCredentials(ctx, deps)

		r.section("proof publication")
		r.checkNotesPush(ctx, deps)

		// Which user each box runs as, and what that user reaches (#227).
		if h, ok := currentBoxHost(); ok {
			r.checkBoxUsers(h)
			// Whether a box's untrusted run is seen by the others' trusted
			// runs (#266).
			r.checkGitGuardDirs(h)
			// Whether each box's docker engine is pinned, which trusted runs
			// need since #268 (#270).
			r.checkDockerPins(h)
			// The QoS a box's gates really get (#212, #349).
			r.checkBoxQoS(h)
		}

		// What this machine's boxes can reach of a cluster (#181).
		if home, err := os.UserHomeDir(); err == nil {
			r.checkBoxKube(home)
		}
	}

	if len(deps.Pipeline.Publish) > 0 {
		r.section("artifacts")
		r.checkArtifacts(ctx, deps, sha, ref)
	}

	if deps.Pipeline.WatchPullRequests() && deps.Pipeline.ForkAdmission() == config.ForksAll {
		// A fork's code runs as this user with this user's files in reach;
		// only its environment is scrubbed (ADR 0006).
		r.section("forks")
		r.warn("watch.forks: all builds every fork pull request without approval, as this user; " +
			"the default, approved, waits for a maintainer's approving review of the exact head")
	}

	r.checkConfinement(deps)

	if len(deps.Pipeline.Services) > 0 {
		r.section("services")
		for _, name := range slices.Sorted(maps.Keys(deps.Pipeline.Services)) {
			svc := deps.Pipeline.Services[name]
			if svc.Port > 0 {
				r.ok("%s from %s, port %d → KILN_SERVICE_%s_HOST/PORT",
					name, svc.Image, svc.Port, strings.ToUpper(strings.ReplaceAll(name, "-", "_")))
			} else {
				r.ok("%s from %s (no port published)", name, svc.Image)
			}
			if !config.ImageDigestPinned(svc.Image) {
				// A warning, not a refusal: a tag works, it just is not the
				// same image every run. Pin it to know what ran beside a gate.
				r.warn("  %s image %s is not pinned by digest; it can change between runs "+
					"(write %s@sha256:…)", name, svc.Image, svc.Image)
			}
			if svc.Ready == "" {
				// Not an error, but it is the cause of the flake that follows:
				// the gate starts the instant the container does, which is
				// well before a database accepts connections.
				r.warn("  %s has no ready: probe; the gate may start before it accepts connections", name)
			}
		}
	}

	if len(deps.Pipeline.Tasks) > 0 {
		r.section("tasks")
		r.checkTasks(deps)
	}
}

// checkConfinement says whether the code of a run without secrets (a pull
// request's) is kept off this user's files. Only Linux can (#66 split 7).
func (r *doctorReport) checkConfinement(deps *boot.Deps) {
	raw, _ := r.setting(deps, "KILN_CONFINE")
	mode, err := execx.ParseConfineMode(raw)
	if err != nil {
		r.section("confinement")
		r.fail("%v", err)
		return
	}
	if !deps.Pipeline.WatchPullRequests() && mode != execx.ConfineRequired {
		return
	}
	r.section("confinement")
	status := execx.ConfineStatusOf(mode)
	if strings.HasPrefix(status, "landlock") {
		r.ok("%s", status)
		return
	}
	r.warn("%s", status)
}

// checkGate warns about a repository with no warden configuration.
//
// Not a failure, because nothing breaks: warden runs its built-in credential
// scan, the gate passes, and Kiln / Prove goes green. That is the problem. A
// green check on a commit whose tests nothing ran is the false assurance the
// whole chain exists to prevent, and the first onboarding run produced exactly
// that.
func (r *doctorReport) checkGate(ctx context.Context, deps *boot.Deps, sha string) {
	if deps.Pipeline.FromStatement() {
		// No gate runs on this box: checkStatement judges it.
		return
	}
	// The commit's own gate file is read either way: the working tree may
	// lack one the commit has.
	defer r.checkStepLimits(ctx, deps, sha)
	for _, name := range []string{".warden.yaml", ".warden.yml"} {
		if _, err := os.Stat(filepath.Join(deps.Dir, name)); err == nil {
			r.ok("%s: the gate kiln runs", name)
			return
		}
	}
	r.warn("no .warden.yaml: the gate runs only warden's built-in credential scan, so a green " +
		"Kiln / Prove means no tests ran — `warden init` writes one for this repository")
}

// checkStepLimits warns of each gate step that allows itself longer than
// a gate phase of the box may take (#424): kiln cuts it off before its own
// limit. It reads the commit's .warden.yaml, the one a gate of that commit
// runs, through git's verified objects: a link there is not followed.
func (r *doctorReport) checkStepLimits(ctx context.Context, deps *boot.Deps, commitish string) {
	commit, err := resolveCommit(ctx, deps, commitish)
	if err != nil {
		r.note("gate step limits: cannot resolve %s: %v", commitish, err)
		return
	}
	raw, found, err := wardenConfigOf(ctx, gitobj.Store{Runner: deps.Runner, Dir: deps.Dir}, commit)
	if err != nil {
		r.note("gate step limits: cannot read the gate of %s: %v", run.ShortSHA(commit), err)
		return
	}
	if !found {
		return
	}
	env, from := r.settings(deps)
	for _, s := range stepsOverPhase(raw, env.PhaseTimeout) {
		r.warn("step %q of the gate allows itself %s, but a gate phase ends after %s (KILN_PHASE_TIMEOUT, from %s): "+
			"a step that runs that long is cut off by kiln before its own limit, and the run ends without a verdict; "+
			"set KILN_PHASE_TIMEOUT above %s in the box's environment, or shorten the step's limit",
			s.step, s.limit, env.PhaseTimeout, from, s.limit)
	}
}

// wardenConfigOf is commit's warden config file, read from store.
func wardenConfigOf(ctx context.Context, store gitobj.Store, commit string) ([]byte, bool, error) {
	for _, name := range []string{".warden.yaml", ".warden.yml"} {
		if body, found, err := store.File(ctx, commit, name); err != nil || found {
			return body, found, err
		}
	}
	return nil, false, nil
}

// checkGateLoad warns about commits the watch loop stopped retrying because
// their gate took a quiet machine past KILN_OVERSUBSCRIBED_LOAD by itself, run
// after run (#211). The fix is in the gate, so it belongs beside the gate.
func (r *doctorReport) checkGateLoad(ledger ports.Ledger, inputs string, now time.Time) {
	for _, stopped := range engine.StoppedBySelfLoad(ledger, inputs, now) {
		r.warn("gate oversubscribes the machine by itself: %s %s came back inconclusive %d times in a row "+
			"(peak load %.1f per core, the gate's own processes %.0f%% of the CPU), so kiln retries it only "+
			"once a day; cap the gate's parallelism (GOMAXPROCS, go test -p, a test runner's workers, or "+
			"parallel: false) and push, or retry it with kiln run --ref %s (judged with this shell's tool "+
			"versions; the box's PATH may differ)",
			truncateRef(stopped.Ref), run.ShortSHA(stopped.SHA), engine.SelfOversubscribedLimit,
			stopped.Load.Peak, 100*stopped.Load.GateShare, stopped.Ref)
	}
}

func (r *doctorReport) checkPipeline(deps *boot.Deps) {
	if !deps.PipelineFound {
		// A library repository legitimately has nothing to publish. Kiln still
		// proves it and still posts the Check.
		r.warn("no %s: kiln will prove every event and publish nothing", config.FileName)
		return
	}
	r.ok("%s parsed", config.FileName)

	for _, event := range []string{"pull_request", "push", "tag"} {
		steps := deps.Pipeline.Steps(event)
		if len(steps) == 0 {
			r.warn("on.%s routes to nothing: this event will be ignored", event)
			continue
		}
		names := make([]string, len(steps))
		for i, s := range steps {
			names[i] = string(s)
		}
		r.ok("on.%s → %s", event, strings.Join(names, ", "))
	}

	if deps.Pipeline.Wants("pull_request", config.StepPublish) {
		// The engine will overrule this at run time. Saying so here saves the
		// operator an afternoon wondering where their image went.
		r.warn("on.pull_request lists publish: the isolation policy always suppresses it — " +
			"a pull request head is a proposal, not a release")
	}
	if deps.Pipeline.Prove.Nox {
		r.ok("prove.nox enabled")
	}
	for i, a := range deps.Pipeline.Publish {
		if !a.SBOM {
			continue
		}
		// Say what the SBOM will and will not contain. A consumer who reads
		// "sbom attached" and assumes the base image is in it has been misled
		// by a true statement.
		r.ok("publish[%d] attaches an sbom — the source tree's declared "+
			"dependencies, not a distro base image's own packages", i)
	}
}

// noxWantedBy reports whether anything in the pipeline needs the scanner, and
// which setting asked for it.
func noxWantedBy(deps *boot.Deps) (bool, string) {
	if deps.Pipeline.Prove.Nox {
		return true, "prove.nox is on"
	}
	for _, a := range deps.Pipeline.Publish {
		if a.SBOM {
			return true, "an artifact sets sbom: true"
		}
	}
	return false, ""
}

func (r *doctorReport) checkToolchain(ctx context.Context, deps *boot.Deps) {
	env, _ := r.settings(deps)
	// Every box builds with the cache, whether it publishes or not (#367).
	r.checkGoCaches(ctx, env)
	// warden is required whenever its gate proves, which is every plan but
	// one built from statements (ADR 0022): there it only makes the source
	// summary a publish attaches.
	path, err := r.lookPath(deps, env.Warden)
	switch {
	case err == nil:
		r.ok("%s at %s", env.Warden, path)
	case !deps.Pipeline.FromStatement():
		r.fail("%s not found: kiln cannot pass a commit without the gate (install warden or set KILN_WARDEN)",
			env.Warden)
	default:
		r.wardenForStatements(deps, env.Warden, strings.EqualFold(env.WardenSigner, "ssh"))
	}

	// nox is needed by two separate switches, and reporting it twice would be
	// noise. Say which one asked for it, because the remedy differs: one is
	// turned off in prove, the other on an artifact.
	if want, why := noxWantedBy(deps); want {
		if _, err := r.lookPath(deps, env.Nox); err != nil {
			r.fail("%s is not installed but %s (install nox, set KILN_NOX, or turn it off)", env.Nox, why)
		} else {
			r.ok("%s installed", env.Nox)
		}
	}

	r.checkPublishTools(ctx, deps)
}

func (r *doctorReport) checkPublishTools(ctx context.Context, deps *boot.Deps) {
	env, _ := r.settings(deps)
	if !deps.Pipeline.WantsPublish() {
		r.ok("no event publishes: docker and cosign are not needed")
		return
	}
	if deps.Dry() {
		r.warn("KILN_DRY=1: publishes will be planned, not performed")
		return
	}

	for _, tool := range []struct{ name, why string }{
		{"docker", "builds the artifact"},
		{"cosign", "signs the digest; verify it at deploy time — nothing downstream checks for you"},
	} {
		if _, err := r.lookPath(deps, tool.name); err != nil {
			r.fail("%s not found: it %s (install it, or set KILN_DRY=1)", tool.name, tool.why)
		} else {
			r.ok("%s installed (%s)", tool.name, tool.why)
		}
	}

	r.checkSigningMode(ctx, deps)
	r.checkReleaseProof(deps.Pipeline, env)
	r.checkClusterCredential(r.lookup(deps))
	r.checkAgeIdentityEnv(signingkey.IsSopsRef(env.CosignKey), r.lookup(deps))
	r.checkTransparencyLog(deps)
}

// checkTransparencyLog says where a signature's log entry goes.
//
// Keyed signing does not mean private signing: cosign still writes every
// signature and attestation to the public Sigstore log unless it is given a
// signing config naming another one. The entry carries the digest, the public
// key and a timestamp — not the image name or the source — but an operator of
// a private service should decide that on purpose, which means doctor has to
// say it.
func (r *doctorReport) checkTransparencyLog(deps *boot.Deps) {
	env, _ := r.settings(deps)
	cfg, root := env.CosignSigningConfig, env.CosignTrustedRoot
	if cfg == "" {
		r.ok("signatures are logged in the public Sigstore transparency log (digest, public key, " +
			"time); KILN_COSIGN_SIGNING_CONFIG and KILN_COSIGN_TRUSTED_ROOT select your own")
		return
	}
	missing := false
	for _, f := range []struct{ name, path string }{
		{"KILN_COSIGN_SIGNING_CONFIG", cfg},
		{"KILN_COSIGN_TRUSTED_ROOT", root},
	} {
		if _, err := os.Stat(f.path); err != nil {
			r.fail("%s=%s cannot be read (%v): every publish would fail after the build and push",
				f.name, f.path, err)
			missing = true
		}
	}
	if !missing {
		r.ok("signatures are logged in a private transparency log: %s, checked against %s", cfg, root)
	}
}

// checkSigningMode reports how publish will sign, and warns when the mode
// cannot work unattended.
//
// This exists because both failure modes are hangs rather than errors. Keyless
// with no ambient OIDC identity drops to the device flow and waits on a browser
// nobody is in front of, until the code expires — which on a multi-image tag
// means some images are signed and some are not, and the tag has to be
// repaired by hand. An encrypted key file with no COSIGN_PASSWORD waits on a
// prompt in the same way. Neither is visible until a release is already
// half-published, so doctor is the right place to say it.
func (r *doctorReport) checkSigningMode(ctx context.Context, deps *boot.Deps) {
	env, _ := r.settings(deps)
	key := env.CosignKey
	if signingkey.IsSopsRef(key) {
		r.checkRepositoryKey(ctx, deps)
		return
	}
	if key == "" {
		if id, ok := ambientOIDC(r.lookup(deps)); ok {
			r.ok("keyless signing: %s provides the identity cosign proves", id)
			return
		}
		r.warn("keyless signing with no OIDC identity in the environment: cosign will fall back " +
			"to the browser device flow and block until it expires — set KILN_COSIGN_KEY " +
			"(a key file, env://VAR, k8s://ns/name, or a KMS URI) for an unattended box")
		return
	}

	if scheme, _, ok := strings.Cut(key, "://"); ok {
		switch scheme {
		case "env":
			// env:// is a reference in syntax and material in fact: cosign
			// reads the key out of this process's environment. Reporting it
			// beside the KMS schemes as "never sits on this box" was a false
			// reassurance about the one remote-looking form that is not
			// remote — and it is inherited by every child process kiln spawns
			// unless the isolation policy scrubs it.
			r.warn("keyed signing from the environment: the private key is IN this process, " +
				"not held remotely — a KMS URI (awskms://, gcpkms://, azurekms://, " +
				"hashivault://) or k8s:// keeps it off the box")
			r.warnIfNoCosignPassword(r.lookup(deps))
			return
		case "k8s":
			// Documented here because the failure is unrecognisable: cosign
			// reads the passphrase from the secret's own cosign.password
			// field, which is what `cosign generate-key-pair k8s://…` writes,
			// and does NOT consult COSIGN_PASSWORD on this path. A secret
			// carrying it under another name fails with a bare "decryption
			// failed" that reads like a wrong key.
			r.ok("keyed signing: k8s://, so the private key never sits on this box " +
				"(the passphrase comes from the secret's own cosign.password field, " +
				"not COSIGN_PASSWORD)")
			if home, err := os.UserHomeDir(); err == nil {
				r.checkK8sSignerKube(home, deps.Dir)
			}
			// The opted-in kubeconfig reaches every push and tag build step, not
			// only cosign (ADR 0012, S1; ADR 0013).
			r.warn("k8s:// needs a cluster credential on this box (%s), and every push and tag build "+
				"step gets it: sign with a repository key instead (KILN_COSIGN_KEY=sops://%s, `kiln signing init`)",
				execx.KubeconfigOptIn, signingkey.DefaultPath)
			return
		default:
			r.ok("keyed signing: %s, so the private key never sits on this box", scheme+"://")
			return
		}
	}
	r.ok("keyed signing with the key file %s", key)
	r.warnIfNoCosignPassword(r.lookup(deps))
}

// checkReleaseProof says whether a box that publishes images on tags can
// prove what an earlier run of a tag published (#374). Without a public key
// it cannot, and a retried release that stopped halfway is refused until the
// operator names each image with --replace-unproven.
func (r *doctorReport) checkReleaseProof(p config.Pipeline, env envconfig.Env) {
	if !p.WatchTags() || !slices.ContainsFunc(p.Publish, func(a config.Artifact) bool { return a.Kind == config.KindImage }) {
		return
	}
	switch {
	case signingkey.IsSopsRef(env.CosignKey):
		r.ok("a tag's release is proven with the repository key's committed cosign.pub, pinned by %s",
			signingkey.VarKeyFingerprint)
	case env.CosignPublicKey != "":
		if _, err := os.ReadFile(env.CosignPublicKey); err != nil {
			r.fail("%s=%s cannot be read (%v): every image publish fails its check after signing",
				publish.PublicKeyVar, env.CosignPublicKey, err)
			return
		}
		r.ok("a tag's release is proven with %s=%s", publish.PublicKeyVar, env.CosignPublicKey)
	default:
		how := "set " + publish.PublicKeyVar + " to the signing key's public key"
		if env.CosignKey == "" {
			how = "keyless signatures cannot be proven; sign with a key and set " + publish.PublicKeyVar
		}
		r.warn("this box publishes images on tags but cannot prove what an earlier run published: "+
			"a retried release that stopped halfway is refused until each image is named with "+
			"kiln run --replace-unproven <image>@<digest>; %s", how)
	}
}

// checkRepositoryKey reports a sops:// key (ADR 0012): the identity item is
// there and the encrypted key is committed at HEAD. Nothing is decrypted;
// the identity's attributes are read, never its value.
func (r *doctorReport) checkRepositoryKey(ctx context.Context, deps *boot.Deps) {
	env, _ := r.settings(deps)
	path, err1 := signingkey.ParseKeyRef(env.CosignKey)
	account, err2 := signingkey.ParseIdentityRef(env.SigningIdentity)
	fps, err3 := signingkey.ParseFingerprints(env.SigningKeyFingerprint)
	if err := errors.Join(err1, err2, err3); err != nil {
		r.fail("repository key: %v", err)
		return
	}
	r.ok("repository key: sops://%s, opened with the age identity in the keychain item %s/%s, "+
		"handed to cosign on fd 3 only", path, signingkey.KeychainService, account)
	// The same check a publish makes before it builds: the key is decrypted,
	// its public half compared with the pin, and zeroed.
	src := &signingkey.Source{
		Runner: deps.Runner, Path: path,
		Identity:     &signingkey.Keychain{Runner: deps.Runner, Account: account, Security: securityBinary, Deadline: keychainDeadline},
		Fingerprints: fps,
		// A file encrypted to a classic recipient opens, and is named (#272).
		Warn: r.warn,
	}
	at, where := keyCommit(ctx, deps, r.remote(deps))
	if err := src.Check(ctx, deps.Dir, at); err != nil {
		r.fail("repository key: %v (checked at %s)", err, where)
	} else {
		r.ok("the key at %s opens with the identity item and is pinned (%s)", where, strings.Join(fps, ", "))
	}
	if slices.ContainsFunc(deps.Pipeline.Publish, func(a config.Artifact) bool { return a.Kind == config.KindBinaries }) {
		r.fail("a binaries artifact is never signed with a repository key: goreleaser runs the " +
			"repository's hooks where it signs (ADR 0012); the release would be refused")
	}
}

// keyCommit is where doctor looks for the encrypted key: the watched branch's
// tip, which the next push and tag on it are built from. Asked of the remote,
// not read from refs/remotes in the clone, which an untrusted run can rewrite
// (#220); and not the checkout's HEAD, which nothing moves (ADR 0009), so on a
// box it lags the merged key PR. HEAD only when the remote cannot be asked or
// its tip is not fetched yet, as on a laptop with no remote, and the report
// says so.
func keyCommit(ctx context.Context, deps *boot.Deps, pin remoteref.Remote) (sha, where string) {
	remote, branch := deps.Pipeline.Watch.Remote, strings.TrimPrefix(deps.Pipeline.Watch.Ref, "refs/heads/")
	if remote == "" {
		remote = "origin"
	}
	if branch == "" {
		branch = "main"
	}
	ref := "refs/heads/" + branch
	tip, found, err := pin.Tip(ctx, remote, ref)
	if err != nil || !found {
		return "HEAD", "HEAD (" + remote + " could not be asked for " + ref + ")"
	}
	if _, err := worktree.ResolveSHA(ctx, deps.Runner, deps.Dir, tip); err != nil {
		return "HEAD", "HEAD (" + ref + " on " + remote + " is not fetched yet)"
	}
	return tip, ref + " on " + remote
}

// checkClusterCredential warns about a cluster credential a publishing box's
// runs get.
//
// Only RollOps touches the cluster. kiln gives every child KUBECONFIG=/dev/null
// unless the box opted into one kubeconfig (KILN_KUBECONFIG, ADR 0013); that
// one reaches every push and tag build step, and on macOS any step can read
// the file it names (ADR 0012, S1). An exported KUBECONFIG is not inherited,
// so it is checkBoxKube's concern, not this one's.
func (r *doctorReport) checkClusterCredential(look lookupFunc) {
	p, _ := look(execx.KubeconfigOptIn)
	if p == "" || p == os.DevNull {
		return
	}
	if _, err := os.Stat(p); err == nil {
		r.warn("%s names %s: a cluster credential on a build box, which every push and tag build step "+
			"gets; a box that signs with a repository key needs none, so drop --kubeconfig from its install "+
			"(only RollOps touches the cluster)", execx.KubeconfigOptIn, p)
	}
}

// ageIdentityVars are sops's ways to an age identity: the identity itself, a
// file holding it, and a command that prints it.
var ageIdentityVars = []string{"SOPS_AGE_KEY", "SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY_CMD"}

// checkAgeIdentityEnv reports an age identity in a publishing box's
// environment, which every push and tag build step inherits unscrubbed. On a
// box that signs with a repository key, the identity belongs only in the
// keychain item (ADR 0012), so that is a failure; elsewhere a warning. Only
// the variable's name is printed, never its value.
func (r *doctorReport) checkAgeIdentityEnv(repositoryKey bool, look lookupFunc) {
	for _, name := range ageIdentityVars {
		if v, _ := look(name); v == "" {
			continue
		}
		msg := name + " is set: an age identity in the box's environment reaches every push and tag " +
			"build step, and opens every key encrypted to it; remove it from the box's unit"
		if repositoryKey {
			r.fail("%s (the identity belongs only in the keychain item, KILN_SIGNING_IDENTITY)", msg)
			continue
		}
		r.warn("%s", msg)
	}
	for _, file := range sopsKeyFiles(look) {
		if _, err := os.Stat(file); err != nil {
			continue
		}
		msg := file + " exists: sops's default age key file, an identity on disk that every process of this " +
			"user can read, and that opens every key encrypted to it; move it into the keychain"
		if repositoryKey {
			r.fail("%s (the identity belongs only in the keychain item, KILN_SIGNING_IDENTITY)", msg)
			continue
		}
		r.warn("%s", msg)
	}
}

// sopsKeyFiles are where sops looks for an age identity when no variable names
// one: $XDG_CONFIG_HOME/sops/age/keys.txt, else the user config directory
// (~/Library/Application Support on macOS, ~/.config elsewhere). Both
// defaults are listed whatever the platform, since either may be left over.
// Only their existence is checked; they are never read.
func sopsKeyFiles(look lookupFunc) []string {
	rel := filepath.Join("sops", "age", "keys.txt")
	var out []string
	if x, _ := look("XDG_CONFIG_HOME"); x != "" {
		out = append(out, filepath.Join(x, rel))
	}
	if home, _ := look("HOME"); filepath.IsAbs(home) {
		out = append(out,
			filepath.Join(home, "Library", "Application Support", rel),
			filepath.Join(home, ".config", rel))
	}
	return out
}

// warnIfNoCosignPassword reports the prompt an unattended run cannot answer.
//
// LookupEnv, not Getenv: an unencrypted key is used by setting COSIGN_PASSWORD
// to the empty string, so "set and empty" is a valid configuration and only
// "unset" is the one that prompts.
//
// Shared by the key-file and env:// paths because both hold material that may
// be encrypted. The KMS and k8s schemes do not: the former never sees a
// passphrase, and the latter reads one from the secret itself.
func (r *doctorReport) warnIfNoCosignPassword(look lookupFunc) {
	if _, set := look("COSIGN_PASSWORD"); !set {
		r.warn("COSIGN_PASSWORD is unset: an encrypted key makes cosign prompt for the " +
			"passphrase, which an unattended run cannot answer (set it to an empty value for " +
			"an unencrypted key)")
	}
}

// ambientOIDC names the identity provider cosign would prove keylessly against,
// if one is present. Absence is the interesting answer — it is what turns
// keyless from correct into a hang.
func ambientOIDC(look lookupFunc) (string, bool) {
	for _, p := range []struct{ env, name string }{
		{"ACTIONS_ID_TOKEN_REQUEST_URL", "GitHub Actions"},
		{"SIGSTORE_ID_TOKEN", "SIGSTORE_ID_TOKEN"},
		{"GITLAB_CI", "GitLab CI"},
		{"BUILDKITE_AGENT_ACCESS_TOKEN", "Buildkite"},
		{"GOOGLE_APPLICATION_CREDENTIALS", "Google workload identity"},
	} {
		if v, _ := look(p.env); v != "" {
			return p.name, true
		}
	}
	return "", false
}

// grantReader is what checkAppGrant asks: the GitHub client, with an App.
type grantReader interface {
	MissingPermissions(ctx context.Context) ([]github.Permission, error)
}

// consequence says what stops working without a permission at kiln's level.
var consequence = map[string]string{
	"pull_requests": "tasks can't open or label their pull requests (with no read access, every pull request is treated as a fork)",
	"checks":        "no check runs are posted",
	"statuses":      "no commit statuses are posted",
	"contents":      "release assets can't be uploaded and pushes with the token fail",
	"metadata":      "the repository can't be read",
}

// checkAppGrant warns about each of kiln's permissions the App installation
// grants below what kiln uses (#170). Tokens ask only for what is granted,
// so the box works within the grant; the operations that need more fail,
// each naming the permission.
func (r *doctorReport) checkAppGrant(ctx context.Context, g grantReader) {
	missing, err := g.MissingPermissions(ctx)
	if err != nil {
		r.fail("could not read the GitHub App installation's permissions, so no token can be minted: %v", err)
		return
	}
	if len(missing) == 0 {
		r.ok("the GitHub App installation grants every permission kiln uses")
		return
	}
	for _, m := range missing {
		granted := m.Granted
		if granted == "" {
			granted = "none"
		}
		r.warn("the GitHub App installation grants %s: %s, kiln uses %s: %s. "+
			"Grant it in the App's settings and accept it on the installation",
			m.Permission, granted, m.Want, consequence[m.Permission])
	}
}

func (r *doctorReport) checkCredentials(ctx context.Context, deps *boot.Deps) {
	env, _ := r.settings(deps)
	switch {
	case deps.ChecksEnabled() && env.GitHubApp():
		if env.GitHubAppInstallationID == "" {
			r.ok("GitHub App %s: installation looked up for this repository, short-lived tokens minted as needed",
				env.GitHubAppID)
		} else {
			r.ok("GitHub App %s (installation %s): short-lived installation tokens, minted as needed",
				env.GitHubAppID, env.GitHubAppInstallationID)
		}
		r.checkAppGrant(ctx, deps.GitHub)
	case deps.ChecksEnabled():
		// Deliberately not promising check runs. The Checks API only accepts a
		// GitHub App token; a personal access token gets a 403 and kiln falls
		// back to commit statuses. Both work as required contexts, and saying
		// "checks will be posted" flatly would be false half the time.
		r.ok("GITHUB_TOKEN present: results post as %q, %q and one per task",
			"Kiln / Prove", "Kiln / Publish")
		r.note("a personal access token posts commit statuses; check runs need a GitHub App")
	default:
		r.warn("no usable GITHUB_TOKEN: no checks, and every pull request is treated as a fork")
	}

	r.checkRegistries(deps)

	// The same keys checkPinnedKeys reads: the box's unit's, else this
	// shell's, so the two sections never disagree.
	keys, from := r.boxSettings(deps).trustedKeys(deps)
	if len(keys) == 0 {
		// Not a failure: a box that always re-proves is correct, just slower.
		r.warn("no KILN_TRUSTED_KEYS (%s): every run re-proves, because kiln only skips for a note "+
			"signed by a key the operator pinned%s", from, r.reproveCostOf(deps))
	} else if len(env.RetiredKeys) == 0 {
		r.ok("%d trusted signing key(s) pinned (%s): a matching warden note may skip the re-prove",
			len(keys), from)
	}
	r.checkRetiredKeys(ctx, deps)
	if env, _ := r.settings(deps); env.SameTreeDry() {
		r.note("KILN_SAME_TREE=dry: each trusted push to the watched branch records whether its same-tree " +
			"parent's proof would stand in for its gate (ADR 0021); nothing is skipped, and kiln status --stats sums it")
	}
}

// checkRetiredKeys reports the retired signers (KILN_RETIRED_KEYS, #323)
// next to the trusted ones, says where they are used, and says when they
// can do nothing. They are used only next to a trusted key: by the tree and
// equivalent proof keys, and by the commit key's skip and the source
// summary when this warden's verify takes them there (warden#510, #330).
func (r *doctorReport) checkRetiredKeys(ctx context.Context, deps *boot.Deps) {
	env, _ := r.settings(deps)
	if len(env.RetiredKeys) == 0 {
		return
	}
	if len(env.TrustedKeys) == 0 {
		r.warn("KILN_RETIRED_KEYS is set without KILN_TRUSTED_KEYS: retired keys are used only next to " +
			"a trusted one, so nothing they signed is lent")
		return
	}
	proofKeys := env.TreeProofs() || env.EquivalentProofs()
	commitKey := provenance.TakesRetiredForCommitKey(ctx, deps.Runner, env.Warden)
	var uses []string
	if proofKeys {
		uses = append(uses, "the tree and equivalent keys")
	}
	if commitKey {
		uses = append(uses, "the commit key's skip and source summary")
	}
	if len(uses) == 0 {
		r.warn("KILN_RETIRED_KEYS is set, but KILN_PROOF_KEY names neither tree nor equivalent, and this " +
			"warden's verify does not take them for the commit key (warden#510): the retired keys do nothing")
		return
	}
	r.ok("%d trusted signing key(s) and %d retired key(s) pinned: a retired key's note or proof is trusted up to "+
		"its last_signed for %s", len(env.TrustedKeys), len(env.RetiredKeys), strings.Join(uses, " and "))
	if !commitKey {
		r.note("the commit key's skip and the source summary refuse a retired key's notes: this warden's verify " +
			"does not take them there (warden#510)")
	}
}

// checkNotesPush dry-runs the push warden makes after a passing gate, the way
// a scheduled box makes it: no terminal, no SSH agent (#193).
//
// The one check here that contacts a remote, because nothing short of the
// push answers it: a passphrase-protected key works from the operator's
// shell, where the agent holds it, and fails under launchd, where the agent
// may not. Each such failure cost a box a full gate rerun. A dry run writes
// nothing to the remote.
func (r *doctorReport) checkNotesPush(ctx context.Context, deps *boot.Deps) {
	remote := deps.Pipeline.Watch.Remote
	if remote == "" {
		remote = "origin"
	}
	res := notesProbe(ctx, deps.GitRunner, deps.Dir, remote)
	const remedy = "`kiln box install` moves a github.com SSH remote to HTTPS with kiln's token; " +
		"or give the box a deploy key without a passphrase (core.sshCommand)"
	switch res.Verdict {
	case gitcred.ProbeOK:
		r.ok("%s accepts a dry-run push of %s with no terminal and no SSH agent (%s)",
			remote, provenance.NotesRef, res.Transport)
	case gitcred.ProbeNoRemote:
		r.note("no remote %q: a gate's note stays on this box", remote)
	case gitcred.ProbeNeedsAgent:
		r.warn("%s (%s) accepts a push of %s only through this shell's SSH agent: a scheduled box "+
			"may not have it, and then passes its gate and cannot publish the proof. %s",
			remote, gitcred.RedactURL(res.URL), provenance.NotesRef, remedy)
	default:
		r.fail("%s (%s) refused a dry-run push of %s with no terminal and no SSH agent: %s. %s",
			remote, gitcred.RedactURL(res.URL), provenance.NotesRef, res.Detail, remedy)
	}
	r.checkWardensPush(ctx, deps.Runner, deps.Dir, remote)
}

// checkRegistries reports whether the box can authenticate to the registries
// this pipeline pushes to.
//
// The push is the last thing a publish does, so a missing login is discovered
// after the gate has run and the image has been built — the most expensive
// possible moment to learn it, and on an unattended box one that repeats every
// tick. This reads docker's own configuration and says so up front.
//
// It deliberately does not contact the registry. Whether the credentials are
// *valid* is a question only the registry can answer, and asking it here would
// turn `kiln doctor` into something that needs the network and a rate-limit
// budget to run.
func (r *doctorReport) checkRegistries(deps *boot.Deps) {
	seen := map[string]bool{}
	for _, a := range deps.Pipeline.Publish {
		if a.Kind != config.KindImage || a.Image == "" {
			continue
		}
		registry := publish.RegistryOf(a.Image)
		if seen[registry] {
			continue
		}
		seen[registry] = true

		switch publish.CheckRegistryCredentials(registry) {
		case publish.CredentialsPresent:
			r.ok("docker credentials for %s", registry)
		case publish.CredentialsMissing:
			r.warn("no docker credentials for %s: `docker login %s` before publishing, "+
				"or the push will fail after the build", registry, registry)
		case publish.CredentialsUnknown:
			// A CI runner may be injecting credentials in a way this cannot
			// see. Saying "not logged in" there would be a false alarm, and a
			// doctor that cries wolf is a doctor nobody reads.
			r.note("could not tell whether %s has credentials; docker's config says nothing either way", registry)
		}
	}
}

// checkTasks lists what will run and when.
//
// A task routed to an event the pipeline ignores is the quiet failure this
// section exists to catch: it parses, it validates, and it never runs, and
// nothing anywhere would have said so.
func (r *doctorReport) checkTasks(deps *boot.Deps) {
	for _, name := range slices.Sorted(maps.Keys(deps.Pipeline.Tasks)) {
		t := deps.Pipeline.Tasks[name]
		r.ok("%s", task.Describe(name, t))

		for _, event := range t.On {
			if event == config.ScheduleEvent {
				continue
			}
			if len(deps.Pipeline.Steps(event)) == 0 {
				r.warn("  tasks.%s runs on %s, which this pipeline routes to nothing",
					name, event)
			}
		}
		r.ok("  posts check %q", ports.TaskName(name))
	}
}

func (r *doctorReport) checkArtifacts(ctx context.Context, deps *boot.Deps, commitish, ref string) {
	sha, err := resolveCommit(ctx, deps, commitish)
	if err != nil {
		r.warn("cannot resolve %q, planning against a placeholder: %v", commitish, err)
		sha = strings.Repeat("0", 40)
	}

	for i, artifact := range deps.Pipeline.Publish {
		events := "every publishing event"
		if len(artifact.On) > 0 {
			events = strings.Join(artifact.On, ", ")
		}
		r.ok("publish[%d] %s on %s", i, artifact.Kind, events)

		switch artifact.Kind {
		case config.KindBinaries:
			r.checkRelease(deps, artifact)
		default:
			r.checkImagePlan(artifact, sha, ref)
		}
	}
}

// planRef picks the ref to plan an artifact against.
//
// Doctor runs on whatever is checked out, which is usually a branch. An
// artifact published only `on: [tag]` can never be built from a branch, so
// planning it there describes a build that cannot happen — and for the common
// `tags: [sha, semver]` it reports "no moving tag" and advises publishing
// semver only on tag events, which is exactly what the config already says. Six
// of those made doctor exit non-zero on a correct pipeline, which is worse than
// no check: the one signal before a release was all noise.
//
// So a tag-only artifact is planned against a tag. The current one if doctor is
// standing on it, otherwise a representative version, labelled as hypothetical.
func planRef(artifact config.Artifact, ref string) (planned string, hypothetical bool) {
	if !artifact.TagOnly() || strings.HasPrefix(ref, "refs/tags/") {
		return ref, false
	}
	return "refs/tags/v0.0.0", true
}

func (r *doctorReport) checkImagePlan(artifact config.Artifact, sha, ref string) {
	planned, hypothetical := planRef(artifact, ref)
	plan, err := publish.BuildPlan(artifact, sha, planned, true)
	if err != nil {
		r.fail("%v", err)
		return
	}
	if hypothetical {
		// Say the plan is for a tag that does not exist. A version number in
		// the output that nobody recognises is otherwise alarming.
		fmt.Fprintf(&r.b, "    (planned against %s — this artifact only publishes on a tag)\n", planned)
	}
	for line := range strings.SplitSeq(strings.TrimRight(plan.String(), "\n"), "\n") {
		fmt.Fprintf(&r.b, "    %s\n", line)
	}
}

// checkRelease reports what a binary release would need, without running one.
// The signing check is the valuable half: it is the difference between a
// release anyone can verify and one nobody can.
func (r *doctorReport) checkRelease(deps *boot.Deps, artifact config.Artifact) {
	fmt.Fprintf(&r.b, "    from %s (%s)\n", artifact.From, artifact.Config)

	path := filepath.Join(deps.Dir, artifact.Config)
	switch err := publish.CheckReleaseSigning(path); {
	case err == nil:
		fmt.Fprintf(&r.b, "    sign %s signs its checksum manifest\n", artifact.Config)
	case errors.Is(err, publish.ErrUnsignedRelease):
		r.fail("%v", err)
	default:
		r.warn("cannot read %s: %v", artifact.Config, err)
	}
}

// resolveCommit turns a commit-ish into an object id via the repository.
func resolveCommit(ctx context.Context, deps *boot.Deps, commitish string) (string, error) {
	res, err := deps.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"rev-parse", "--verify", commitish + "^{commit}"}, Dir: deps.Dir,
	})
	if err != nil {
		return "", err
	}
	return res.Output(), nil
}

// checkPolicy loads a verification policy and prints what it would require.
//
// "It parses" is the smaller half. The value is the list: a policy author can
// see that the rule they thought they wrote is the rule that will run, which
// is the failure a silently-ignored field would otherwise cause at the worst
// possible time.
func checkPolicy(io IO, path string) error {
	p, err := policyfile.Load(path)
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	io.print(path + " requires:\n")
	for _, c := range p.Checks() {
		io.print("  - " + c + "\n")
	}
	return nil
}

// checkRemotePin reports the URL trusted decisions ask (#220) and where it
// came from. The clone's own URL is read only to say when the two disagree:
// it is never what is asked.
func (r *doctorReport) checkRemotePin(ctx context.Context, deps *boot.Deps) {
	pin := r.remote(deps)
	_, from := r.settings(deps)
	if pin.Err != nil {
		r.warn("remote %s: no URL pinned (%v; read from %s): push and tag claims are refused, :latest does not "+
			"move and the watch cannot discover the branch", pin.Name, pin.Err, from)
		return
	}
	r.ok("remote %s asked at %s (%s, from %s): trusted decisions never read the clone's URL",
		pin.Name, gitcred.RedactURL(pin.URL), pin.From, from)
	res, err := deps.Runner.Run(ctx, execx.Cmd{Name: "git", Args: []string{"remote", "get-url", "--", pin.Name}, Dir: deps.Dir})
	if clone := strings.TrimSpace(res.Stdout); err == nil && clone != "" && boot.CanonicalRemoteURL(clone) != pin.URL {
		r.warn("the clone's %s is %s, not the pinned URL: if that is the repository you mean, "+
			"set KILN_REMOTE_URL to it and reinstall the box; if not, the clone's configuration was changed",
			pin.Name, gitcred.RedactURL(clone))
	}
}

// checkGitFilters warns about a repository whose checkout HEAD stores files
// in Git LFS while KILN_GIT_FILTERS does not allow git-lfs: its checkouts
// hold pointer files, and builds made from them are signed all the same
// (#238).
func (r *doctorReport) checkGitFilters(ctx context.Context, deps *boot.Deps) {
	switch {
	case deps.Checkout.LFS != "":
		r.ok("Git LFS: checkouts run %s (KILN_GIT_FILTERS=lfs) against the pinned remote", deps.Checkout.LFS)
	case worktree.NamesLFS(ctx, deps.Runner, deps.Dir, "HEAD", nil):
		r.warn("this repository stores files in Git LFS, but KILN_GIT_FILTERS does not allow lfs: " +
			"checkouts hold pointer files and builds are made from them; set KILN_GIT_FILTERS=lfs and reinstall the box")
	}
}

// checkSummarySigner checks the SSH key the box names for warden to sign
// source summaries with, as warden will use it: warden falls back to its own
// key, silently, when the key or the .pub beside it cannot be read (review of
// #246, N1). It then compares that signer with the key the box checkout's
// gate signs with, so a consumer pinning the gate's key accepts the summary
// (#242). warden itself names the gate's key (`warden key show` in the
// checkout): its configuration with extends: resolved, the way warden reads
// it, never kiln's reading of one file (#252). The checkout is asked only to
// say so; it never names the summary signer.
func (r *doctorReport) checkSummarySigner(ctx context.Context, deps *boot.Deps) {
	env, _ := r.settings(deps)
	summary := ""
	if strings.EqualFold(env.WardenSigner, "ssh") {
		fp, err := sshkey.Fingerprint(env.WardenSSHKey)
		if err != nil {
			r.fail("KILN_WARDEN_SSH_KEY: %v: warden would sign source summaries with its own key instead", err)
			return
		}
		summary = fp
	}
	gate, _, err := r.boxSettings(deps).signer(ctx, deps)
	switch {
	case err != nil:
		r.warn("cannot tell which key the gate signs with (%v): check that source summaries are signed "+
			"with the key consumers pin", err)
		if summary != "" {
			r.ok("source summaries are signed with the SSH key %s (%s)", env.WardenSSHKey, summary)
		}
	case summary == "" && isSSHFingerprint(gate):
		r.warn("the gate signs with the SSH key %s (.warden.yaml, extends: included), but source summaries "+
			"are signed with warden's own key: set KILN_WARDEN_SIGNER=ssh and KILN_WARDEN_SSH_KEY to that key, "+
			"and reinstall the box", gate)
	case summary != "" && gate != summary:
		r.warn("the gate signs with %s, but source summaries are signed with the SSH key %s (%s): a consumer "+
			"pinning one rejects the other; name the gate's key in KILN_WARDEN_SSH_KEY", gate, env.WardenSSHKey, summary)
	case summary != "":
		r.ok("source summaries are signed with the SSH key %s (%s), the gate's", env.WardenSSHKey, summary)
	}
}

// gateSigner is the fingerprint of the key warden signs the box checkout's
// gate with, as `warden key show` prints it there.
func gateSigner(ctx context.Context, deps *boot.Deps) (string, error) {
	bin := deps.Env.Warden
	if bin == "" {
		bin = envconfig.DefaultWarden
	}
	return signerOf(ctx, deps, bin)
}

// signerOf is gateSigner for the warden bin.
func signerOf(ctx context.Context, deps *boot.Deps, bin string) (string, error) {
	res, err := deps.Runner.Run(ctx, execx.Cmd{Name: bin, Args: []string{"key", "show"}, Dir: deps.Dir})
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		if fp, ok := strings.CutPrefix(strings.TrimSpace(line), "fingerprint:"); ok && strings.TrimSpace(fp) != "" {
			// Accepted, and so printed, only in a fingerprint form.
			if fp = strings.TrimSpace(fp); !isWardenFingerprint(fp) && !isSSHKeyFingerprint(fp) {
				return "", errors.New("warden key show named a key in no fingerprint form")
			}
			return fp, nil
		}
	}
	return "", errors.New("warden key show named no fingerprint")
}

// isSSHFingerprint says whether a warden signer fingerprint is an SSH key's
// (ssh.FingerprintSHA256), not warden's own key's.
func isSSHFingerprint(fp string) bool { return strings.HasPrefix(fp, "SHA256:") }

// printRefusal says, before doctor fails on it, that a guard keeps this box
// from building, since when its ticks have recorded it, and what clears it
// (#351). The guard's own message, which follows, names the files.
func printRefusal(io IO, opts boot.Options, err error) {
	r, ok := ports.RefusalOf(err)
	if !ok {
		return
	}
	since := ""
	rec, dir, recorded, rerr := boot.RefusalRecord(opts)
	if rerr == nil && recorded && rec.Kind == r.Kind {
		since = " since " + refusalTime(rec.Since)
	}
	if rerr != nil || dir == "" {
		dir = "."
	}
	io.printf("refusing  this box refuses to build%s: %s\n  clear: %s\n\n", since, r.Reason, clearCommand(r.Kind, "--dir "+dir))
}

// printRecordedRefusal says, on a boot that passed, a refusal the box's
// ticks recorded: the git or container guard refuses a trusted run, never a
// boot (#351 review). A record of the tools' is not: this boot just
// verified them, and the next tick ends it.
func printRecordedRefusal(io IO, opts boot.Options) {
	rec, dir, ok, err := boot.RefusalRecord(opts)
	if err != nil || !ok || rec.Kind == ports.RefusalTools.Kind {
		return
	}
	r, known := ports.RefusalOfKind(rec.Kind)
	if !known {
		return
	}
	io.printf("refusing  this box refuses trusted runs since %s: %s\n  clear: %s\n\n",
		refusalTime(rec.Since), r.Reason, clearCommand(r.Kind, "--dir "+dir))
}

// reproveWindow is how far back doctor counts what re-proving cost.
const reproveWindow = 7 * 24 * time.Hour

// reproveCostOf says what re-proving cost this box over reproveWindow, from
// its ledger (#373), or nothing when the ledger has no gate to count.
func (r *doctorReport) reproveCostOf(deps *boot.Deps) string {
	if deps == nil || deps.Store == nil {
		return ""
	}
	runs, err := deps.Store.List()
	if err != nil {
		return ""
	}
	n, total := reproveCost(runs, time.Now())
	if n == 0 {
		return ""
	}
	noun := "runs"
	if n == 1 {
		noun = "run"
	}
	return fmt.Sprintf("; the last 7 days: %d %s re-proved, %s of gate time", n, noun, total.Round(time.Second))
}

// reproveCost counts the runs of the last reproveWindow that ran the gate
// rather than inheriting a proof, and their recorded gate time. A run
// without a readable gate time is not counted.
func reproveCost(runs []*run.Run, now time.Time) (int, time.Duration) {
	var (
		n     int
		total time.Duration
	)
	for _, r := range runs {
		if r.Skipped || r.Timing == nil || now.Sub(r.StartedAt) > reproveWindow {
			continue
		}
		gate, err := time.ParseDuration(r.Timing.Gate)
		if err != nil || gate <= 0 {
			continue
		}
		n++
		total += gate
	}
	return n, total
}

// wardenForStatements judges a missing warden on a box whose plan builds
// from statements: no gate runs, so only a publish's source summary needs
// it, and that only fails the publish when the box names an SSH key to
// sign summaries with.
func (r *doctorReport) wardenForStatements(deps *boot.Deps, warden string, sshSigner bool) {
	switch {
	case !deps.Pipeline.WantsPublish() || deps.Dry():
		r.ok("%s not found: not needed, no gate runs on this box (the plan builds from statements)", warden)
	case sshSigner:
		r.fail("%s not found: the box signs source summaries with an SSH key (KILN_WARDEN_SIGNER=ssh), "+
			"which warden makes, so every publish fails (install warden or set KILN_WARDEN)", warden)
	default:
		r.warn("%s not found: no gate runs on this box, but no source summary will be attached to what it "+
			"publishes (install warden or set KILN_WARDEN)", warden)
	}
}
