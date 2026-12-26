// Package publish turns a proven commit into a signed image.
//
// The output is a contract, not a convenience: an immutable `sha-<short>` tag
// for RollOps to pin, at least one moving tag for its imagePolicy to follow, a
// digest, and a cosign signature over that digest. Anything less is a failure,
// because RollOps enforces the signature at apply time and an unsigned image
// is one it will refuse to ship.
//
// Kiln produces; it never enforces at apply time and it never deploys.
package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.klarlabs.de/fortify/retry"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/attest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/freshcache"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/worktree"
)

// ErrToolMissing reports that docker or cosign is not installed. This is a
// publish failure, never a silent skip: a pipeline that quietly stopped
// signing would hand RollOps an artifact it will refuse, and the operator
// would learn about it at deploy time instead of build time.
var ErrToolMissing = errors.New("required tool missing")

// Docker is the real publisher.
type Docker struct {
	Runner execx.Runner
	Log    ports.Logger
	// PublishLock is held while the publish's builder lives (ADR 0017):
	// a trusted run's start checks never see it, and never remove it as a
	// leftover. Nil takes none.
	PublishLock PublishLock
	// BuildKitImage is the image the builder runs (KILN_BUILDKIT_IMAGE),
	// pinned by digest. Empty is kiln's pin, DefaultBuildKitImage.
	BuildKitImage string
	// FreshDir is where each image build's own empty caches are made; empty
	// is the system's temporary directory.
	FreshDir string
	// Tips is the watched remote as boot pinned it. A branch build moves
	// :latest and the version tags only for its tip (#144, #220).
	Tips remoteref.Remote
	// Filters are the filter drivers its checkout may run (#238).
	Filters worktree.Filters
	// Docker and Cosign are the binary names, overridable for testing and for
	// podman-compatible shims.
	Docker string
	Cosign string
	// PushRetry and SignRetry bound the transient-failure retries. Zero uses
	// the defaults, which are tuned for a registry having a bad minute rather
	// than for a registry that is down.
	PushRetries int
	// SigningKey selects keyed signing (KILN_COSIGN_KEY). Empty stays keyless.
	// See envconfig.Env.CosignKey for what the value may be and why a
	// self-hosted builder needs one.
	SigningKey string
	// Keys, when set, signs with the repository's own key (KILN_COSIGN_KEY=
	// sops://…, ADR 0012) and SigningKey is not used. The key is decrypted
	// and zeroed before the build, so a box that cannot sign finds out before
	// it pushes; decrypted again after the push, handed to each cosign
	// signing call on fd 3 and to nothing else, and zeroed when the publish
	// ends. A failure fails the publish; nothing falls back to another key.
	Keys KeySource
	// SigningConfig and TrustedRoot point cosign at a private Sigstore
	// instance (KILN_COSIGN_SIGNING_CONFIG, KILN_COSIGN_TRUSTED_ROOT). Empty
	// keeps cosign's default, the public one.
	SigningConfig string
	TrustedRoot   string
	// Nox is the scanner used to build an SBOM when an artifact asks for one
	// (KILN_NOX). Only read when artifact.sbom is set.
	Nox string

	// Proof, when set, verifies each image once after it is signed and
	// attested, with the box's public key (#374): a public key that is not
	// the signing key's pair shows in the first release, not when a later
	// one is completed.
	Proof *Release
}

// KeySource opens a repository signing key for one publish.
type KeySource interface {
	// Check reports whether Open succeeds, holding nothing afterwards.
	Check(ctx context.Context, repoDir, sha string) error
	// Open decrypts the key at the commit. The caller closes it.
	Open(ctx context.Context, repoDir, sha string) (*signingkey.Key, error)
}

// NewDocker builds a publisher.
func NewDocker(r execx.Runner, log ports.Logger) *Docker {
	if log == nil {
		log = obs.Discard()
	}
	return &Docker{Runner: r, Log: log, Docker: "docker", Cosign: "cosign", PushRetries: 3}
}

// signingArgs prefixes a cosign signing invocation with the configured key
// and, when set, the private Sigstore instance to log to. See cosignSigning.
//
// Keyed and keyless are the same command with one flag between them, so the
// two paths share every retry, every error and every test — a keyed signature
// cannot silently take a different route through this package than the keyless
// one it replaced.
func (d *Docker) signingArgs(args ...string) []string {
	return cosignSigning(d.SigningKey, d.SigningConfig, d.TrustedRoot, args...)
}

// Publish builds the image from a fresh checkout, pushes every tag, resolves
// the digest and signs it.
func (d *Docker) Publish(ctx context.Context, req ports.PublishRequest) (ports.PublishResult, error) {
	if err := d.preflight(); err != nil {
		return ports.PublishResult{}, err
	}
	if d.Keys != nil {
		// Before anything is built or pushed: a box that cannot sign should
		// not leave an unsigned image in the registry.
		if err := d.Keys.Check(ctx, req.RepoDir, req.SHA); err != nil {
			return ports.PublishResult{}, fmt.Errorf("publish: repository signing key: %w", err)
		}
	}

	plan, err := BuildPlan(req.Artifact, req.SHA, req.Ref, movable(ctx, d.Tips, d.Log, req.Remote, req.SHA, req.Ref))
	if err != nil {
		return ports.PublishResult{}, err
	}

	set, err := freshCaches(d.FreshDir)
	if err != nil {
		return ports.PublishResult{}, err
	}
	defer closeFresh(set, d.Log)
	builder, err := openBuilder(ctx, d.Runner, d.Docker, d.Log, false, builderOpts{lock: d.PublishLock, image: d.BuildKitImage})
	if err != nil {
		return ports.PublishResult{}, err
	}
	defer builder.Close()

	var result ports.PublishResult
	err = worktree.WithFiltered(ctx, d.Runner, req.RepoDir, req.SHA, d.Filters, func(dir string) error {
		var inner error
		result, inner = d.build(ctx, req, plan, dir, set, builder.name)
		return inner
	})
	return result, err
}

// preflight fails before any work happens when the toolchain is incomplete.
// Discovering a missing cosign *after* pushing would leave an unsigned image
// in the registry that RollOps cannot deploy and nobody remembers to clean up.
func (d *Docker) preflight() error {
	if _, err := d.Runner.LookPath(d.Docker); err != nil {
		return fmt.Errorf("%w: %s is required to build the artifact "+
			"(install it, or set KILN_DRY=1 to print the tag plan instead): %w", ErrToolMissing, d.Docker, err)
	}
	if _, err := d.Runner.LookPath(d.Cosign); err != nil {
		return fmt.Errorf("%w: %s is required because RollOps refuses to deploy an unsigned digest "+
			"(install cosign, or set KILN_DRY=1): %w", ErrToolMissing, d.Cosign, err)
	}
	return nil
}

func (d *Docker) build(ctx context.Context, req ports.PublishRequest, plan Plan, dir string, set *freshcache.Set, builder string) (ports.PublishResult, error) {
	multiArch := len(plan.Platforms) > 1

	var digest string
	var err error
	if multiArch {
		digest, err = d.buildxPush(ctx, req, plan, dir, set, builder)
	} else {
		digest, err = d.classicBuildPush(ctx, req, plan, dir, set, builder)
	}
	if err != nil {
		return ports.PublishResult{}, err
	}

	reference := plan.Image + "@" + digest
	// Opened only now, after the build and the push, and closed on every path
	// out: the key is in memory for the signing calls and no longer.
	key, err := d.openKey(ctx, req)
	if err != nil {
		return ports.PublishResult{}, err
	}
	defer key.Close()

	if err := d.sign(ctx, key, reference, req); err != nil {
		return ports.PublishResult{}, err
	}
	if err := d.attest(ctx, key, plan, plan.Image, digest, reference, req); err != nil {
		return ports.PublishResult{}, err
	}
	if d.Proof != nil {
		if err := d.Proof.Confirm(ctx, req, reference); err != nil {
			return ports.PublishResult{}, err
		}
	}
	if err := d.attachSBOM(ctx, key, reference, req); err != nil {
		return ports.PublishResult{}, err
	}
	if err := d.attachSourceSummary(ctx, reference, req); err != nil {
		return ports.PublishResult{}, err
	}

	return ports.PublishResult{
		Kind:      config.KindImage,
		Digest:    digest,
		Reference: reference,
		Tags:      plan.Refs(),
		Signed:    true,
		Attested:  true,
	}, nil
}

// attest attaches SLSA build provenance to the digest.
//
// It runs after signing and before the result is reported, and a failure
// fails the publish. That is deliberate: an image in the registry carrying a
// signature but no provenance is one whose origin cannot be checked, and
// "signed by someone" is a much weaker claim than the one kiln exists to
// make. Better to fail a build than to quietly downgrade what shipped.
// imageAttestInput is the attestation input for one image. Build arguments come
// from the plan, not the config: the provenance must record the values the
// image was built with, and a ${kiln.*} placeholder is only a template.
func imageAttestInput(plan Plan, image, digest string, req ports.PublishRequest) ports.AttestInput {
	in := req.Provenance
	in.SubjectName = image
	in.SubjectDigest = digest
	in.ArtifactKind = string(config.KindImage)
	if in.Config == "" {
		in.Config = req.Artifact.Dockerfile
	}
	// Two images can share a commit and a Dockerfile and differ only by their
	// build arguments; without recording them the attestations are identical
	// while the images are not.
	in.BuildArgs = plan.Args
	// Ids only — a provenance statement is published beside the image.
	in.SecretIDs = req.Artifact.SecretIDs()
	// The plan entry it was built from, so a later run of the tag can prove
	// this image is its plan's before reusing it (#374).
	in.PlanEntry = req.Artifact.EntryDigest()

	return in
}

func (d *Docker) attest(
	ctx context.Context, key *signingkey.Key, plan Plan, image, digest, reference string, req ports.PublishRequest,
) error {
	in := imageAttestInput(plan, image, digest, req)

	stmt, err := attest.Build(in)
	if err != nil {
		return fmt.Errorf("publish: %w", err)
	}
	path, cleanup, err := writePredicate(stmt)
	if err != nil {
		return err
	}
	defer cleanup()

	err = d.cosignSign(ctx, "cosign attest", key, req,
		"attest", "--yes",
		"--type", attest.CosignType,
		"--predicate", path,
		reference,
	)
	if err != nil {
		return fmt.Errorf("publish: cosign attest %s: %w", reference, err)
	}
	d.Log.Info("provenance attached", "reference", reference, "commit", in.SHA)
	return nil
}

// attachSBOM scans the checked-out source and attaches a CycloneDX inventory
// to the same digest the provenance hangs off.
//
// Provenance answers "where did this come from". It cannot answer "what is
// inside it", which is the question an incident opens with, and which is
// otherwise reconstructed by hand from a commit. Both attestations live on the
// digest, so a consumer joins them with cosign and nothing else — no clone, no
// build system, no kiln.
//
// The scan runs against req.RepoDir, the worktree this publish already built
// from, so the inventory describes the commit that produced the image rather
// than whatever is checked out on the box.
//
// A failure here fails the publish. The alternative — attaching provenance and
// quietly skipping the inventory — produces an artifact that looks complete
// and is missing the half somebody will later assume is there, which is the
// failure mode this whole chain exists to avoid.
func (d *Docker) attachSBOM(ctx context.Context, key *signingkey.Key, reference string, req ports.PublishRequest) error {
	if !req.Artifact.SBOM {
		return nil
	}

	dir, err := os.MkdirTemp("", "kiln-sbom-*")
	if err != nil {
		return fmt.Errorf("publish: sbom workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// --offline because a publish already knows what it built: an inventory
	// that varies with a vulnerability feed's availability is not a property
	// of the artifact, and this attestation is meant to be a fact about it.
	if _, err := d.Runner.Run(ctx, execx.Cmd{
		Name:   d.nox(),
		Args:   []string{"scan", ".", "--format", "cdx", "--output", dir, "--offline"},
		Dir:    req.RepoDir,
		Stdout: req.Output, Stderr: req.Output,
	}); err != nil {
		return fmt.Errorf("publish: nox scan for sbom: %w", err)
	}

	path := filepath.Join(dir, "sbom.cdx.json")
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("publish: nox produced no sbom at %s: %w", path, err)
	}

	if err := d.cosignSign(ctx, "cosign attest sbom", key, req,
		"attest", "--yes",
		"--type", "cyclonedx",
		"--predicate", path,
		reference,
	); err != nil {
		return fmt.Errorf("publish: cosign attest sbom %s: %w", reference, err)
	}
	d.Log.Info("sbom attached", "reference", reference)
	return nil
}

// nox is the scanner binary, defaulting to the name on PATH.
func (d *Docker) nox() string {
	if d.Nox == "" {
		return "nox"
	}
	return d.Nox
}

// attachSourceSummary republishes Warden's verification summary against the
// artifact.
//
// A second attestation rather than a field inside the first, because they are
// different claims by different authorities: kiln's provenance says where the
// artifact came from, warden's summary says the source was gated. Keeping them
// separate lets a consumer require each on its own terms, and lets it check
// that the commit warden verified is the commit kiln built — which is the join
// that stops a gated commit's summary being attached to an artifact built from
// an ungated one.
//
// Absent is not fatal. A repository still adopting warden publishes artifacts
// with build provenance and no source summary; refusing would make adoption
// all-or-nothing.
func (d *Docker) attachSourceSummary(ctx context.Context, reference string, req ports.PublishRequest) error {
	if len(req.SourceVSA) == 0 {
		return nil
	}

	envelope, vsa, err := attest.ParseEnvelope(req.SourceVSA)
	if err != nil {
		// Something was produced but is not a signed summary. Attaching it
		// would put a claim in the registry nobody can check, and signing it
		// here would make it kiln's claim rather than warden's.
		d.Log.Warn("skipping the source summary", "err", err)
		return nil
	}
	if !vsa.Passed() {
		// Kiln does not publish a failing verdict as though it were a pass.
		// Reaching here at all means prove succeeded, so this is a
		// contradiction worth failing on rather than papering over.
		return fmt.Errorf("publish: warden reports %q for this commit", vsa.Predicate.VerificationResult)
	}
	if commit := vsa.SourceCommit(); commit != "" && req.SHA != "" && commit != req.SHA {
		// The summary is about a different commit than the one being built.
		// Attaching it would manufacture exactly the mismatch a consumer's
		// join is there to catch.
		return fmt.Errorf("publish: the source summary is for %s but this build is of %s",
			shortSHA(commit), shortSHA(req.SHA))
	}

	path, cleanup, err := writeBytes(req.SourceVSA)
	if err != nil {
		return err
	}
	defer cleanup()

	// `attach`, not `attest`. attest would sign the payload with kiln's key and
	// discard warden's signature, turning warden's claim into kiln's account of
	// it. attach uploads the envelope byte for byte, so what a consumer
	// verifies is the signature warden made.
	if err := d.withRetry(ctx, "cosign attach attestation", func(ctx context.Context) error {
		_, e := d.Runner.Run(ctx, execx.Cmd{
			Name:   d.Cosign,
			Args:   []string{"attach", "attestation", "--attestation", path, reference},
			Dir:    req.RepoDir,
			Stdout: req.Output, Stderr: req.Output,
		})
		return e
	}); err != nil {
		return fmt.Errorf("publish: cosign attach source summary: %w", err)
	}

	d.Log.Info("source summary attached",
		"reference", reference, "verifier", vsa.Predicate.Verifier.ID,
		"signed_by", envelope.KeyID(), "levels", vsa.Predicate.VerifiedLevels)
	return nil
}

// writePredicate spills the statement to a file for cosign to read. cosign
// takes a path, not stdin, so there is no way to avoid the temp file.
func writePredicate(stmt attest.Statement) (path string, cleanup func(), err error) {
	// The predicate body, not the statement: cosign builds the statement
	// around it and derives the subject from the artifact itself.
	data, err := stmt.PredicateJSON()
	if err != nil {
		return "", func() {}, err
	}
	return writeBytes(data)
}

// writeBytes spills a predicate body to a file for cosign to read. cosign
// takes a path, not stdin, so there is no way to avoid the temp file.
func writeBytes(data []byte) (path string, cleanup func(), err error) {
	f, err := os.CreateTemp("", "kiln-predicate-*.json")
	if err != nil {
		return "", func() {}, fmt.Errorf("publish: create predicate file: %w", err)
	}
	name := f.Name()
	cleanup = func() { _ = os.Remove(name) }

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		cleanup()
		return "", func() {}, fmt.Errorf("publish: write predicate: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("publish: close predicate: %w", err)
	}
	return name, cleanup, nil
}

// buildEnv prepares the environment a build runs under, and refuses to start a
// build whose secrets are not actually present.
//
// CHECKED BEFORE THE BUILD, not left to docker. An unset variable reaches
// BuildKit as an empty secret, and what happens next depends entirely on the
// Dockerfile: `npm ci` against a private registry 401s several minutes in with
// a message about the registry, while a Dockerfile that tolerates an empty
// credential would publish a signed artifact built without it. Naming the
// missing variable up front costs nothing and cannot be misread.
//
// Nil env (inherit the parent's) when there are no secrets, which is what every
// build did before this existed.
func buildEnv(plan Plan) ([]string, error) {
	if len(plan.Secrets) == 0 {
		return nil, nil
	}

	var missing []string

	for _, id := range plan.SecretIDs() {
		name := plan.Secrets[id]
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf(
			"publish: build secret(s) unset in the environment: %s — the pipeline names them, the box supplies them",
			strings.Join(missing, ", "))
	}

	// BuildKit is required for --secret and is the default in current docker,
	// but an older daemon or DOCKER_BUILDKIT=0 in the operator's shell would
	// otherwise fail on an unknown flag. Explicit beats inherited here.
	return append(os.Environ(), "DOCKER_BUILDKIT=1"), nil
}

// classicBuildPush is the single-platform path: a build on the publish's own
// builder, loaded into the engine, one push per tag, then read the digest the
// registry assigned.
func (d *Docker) classicBuildPush(ctx context.Context, req ports.PublishRequest, plan Plan, dir string, set *freshcache.Set, builder string) (string, error) {
	args := []string{"buildx", "build", "--builder", builder, "--load", "--platform", plan.Platforms[0], "-f", plan.Dockerfile}
	args = append(args, plan.BuildArgFlags()...)
	args = append(args, plan.SecretFlags()...)
	for _, ref := range plan.Refs() {
		args = append(args, "-t", ref)
	}
	// A build arg rather than a label so a Dockerfile can stamp the commit into
	// the binary it produces; the OCI label below records it either way.
	args = append(args,
		"--label", "org.opencontainers.image.revision="+req.SHA,
		"--label", "org.opencontainers.image.source="+plan.Image,
		plan.Context)

	env, err := buildEnv(plan)
	if err != nil {
		return "", err
	}
	// The image is built by the daemon, not from the host's caches; the
	// set keeps every build command a publish starts on the same footing.
	env = set.Env(env)

	if _, err := d.Runner.Run(ctx, execx.Cmd{
		Name: d.Docker, Args: args, Dir: dir, Env: env,
		Stdout: req.Output, Stderr: req.Output,
	}); err != nil {
		return "", fmt.Errorf("publish: docker build: %w", err)
	}

	for _, ref := range plan.Refs() {
		if err := d.push(ctx, ref, dir, req); err != nil {
			return "", err
		}
	}
	return d.resolveDigest(ctx, plan.Image, plan.SHATag, dir)
}

// buildxPush is the multi-platform path. A multi-arch image cannot exist in
// the local daemon's image store, so buildx builds and pushes in one step and
// reports the manifest-list digest through a metadata file.
func (d *Docker) buildxPush(ctx context.Context, req ports.PublishRequest, plan Plan, dir string, set *freshcache.Set, builder string) (string, error) {
	metaFile, err := os.CreateTemp("", "kiln-buildx-*.json")
	if err != nil {
		return "", fmt.Errorf("publish: create metadata file: %w", err)
	}
	metaPath := metaFile.Name()
	_ = metaFile.Close()
	defer func() { _ = os.Remove(metaPath) }()

	args := []string{
		"buildx", "build", "--builder", builder,
		"--platform", strings.Join(plan.Platforms, ","),
		"-f", plan.Dockerfile,
		"--label", "org.opencontainers.image.revision=" + req.SHA,
		"--metadata-file", metaPath,
		"--push",
	}
	args = append(args, plan.BuildArgFlags()...)
	args = append(args, plan.SecretFlags()...)
	for _, ref := range plan.Refs() {
		args = append(args, "-t", ref)
	}
	args = append(args, plan.Context)

	env, err := buildEnv(plan)
	if err != nil {
		return "", err
	}
	// The image is built by the daemon, not from the host's caches; the
	// set keeps every build command a publish starts on the same footing.
	env = set.Env(env)

	if err := d.withRetry(ctx, "docker buildx build", func(ctx context.Context) error {
		_, err := d.Runner.Run(ctx, execx.Cmd{
			Name: d.Docker, Args: args, Dir: dir, Env: env,
			Stdout: req.Output, Stderr: req.Output,
		})
		return err
	}); err != nil {
		return "", fmt.Errorf("publish: docker buildx build: %w", err)
	}

	return readBuildxDigest(metaPath)
}

func readBuildxDigest(path string) (string, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("publish: read buildx metadata: %w", err)
	}
	var meta struct {
		Digest string `json:"containerimage.digest"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return "", fmt.Errorf("publish: parse buildx metadata: %w", err)
	}
	if meta.Digest == "" {
		return "", errors.New("publish: buildx reported no image digest")
	}
	return meta.Digest, nil
}

// push sends one tag, retrying transient registry failures. A registry 500 or
// a dropped connection mid-layer is common enough that failing the whole run
// on the first one would make unattended watch unusable.
func (d *Docker) push(ctx context.Context, ref, dir string, req ports.PublishRequest) error {
	err := d.withRetry(ctx, "docker push "+ref, func(ctx context.Context) error {
		_, err := d.Runner.Run(ctx, execx.Cmd{
			Name: d.Docker, Args: []string{"push", ref}, Dir: dir,
			Stdout: req.Output, Stderr: req.Output,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("publish: push %s: %w", ref, err)
	}
	return nil
}

// resolveDigest reads back what the registry actually stored.
//
// The digest is taken from the registry's answer rather than computed locally,
// because the digest RollOps will pin is the one the registry knows. An image
// can carry several RepoDigests when it has been pushed to more than one
// repository, so the entry is matched against the image being published.
func (d *Docker) resolveDigest(ctx context.Context, image, ref, dir string) (string, error) {
	res, err := d.Runner.Run(ctx, execx.Cmd{
		Name: d.Docker,
		Args: []string{"image", "inspect", "--format", "{{json .RepoDigests}}", ref},
		Dir:  dir,
	})
	if err != nil {
		return "", fmt.Errorf("publish: inspect %s: %w", ref, err)
	}

	var repoDigests []string
	if err := json.Unmarshal([]byte(res.Output()), &repoDigests); err != nil {
		return "", fmt.Errorf("publish: parse RepoDigests for %s: %w", ref, err)
	}
	for _, rd := range repoDigests {
		repo, digest, ok := strings.Cut(rd, "@")
		if ok && repo == image {
			return digest, nil
		}
	}
	if len(repoDigests) == 0 {
		return "", fmt.Errorf("publish: %s has no registry digest — the push did not take effect", ref)
	}
	return "", fmt.Errorf("publish: none of %v belongs to %s", repoDigests, image)
}

// sign signs the digest, not a tag. A tag is mutable; signing one would attest
// to whatever that tag points at when someone checks, which is not a claim
// worth making.
func (d *Docker) sign(ctx context.Context, key *signingkey.Key, reference string, req ports.PublishRequest) error {
	// --yes suppresses the keyless confirmation prompt; an unattended watch
	// tick has no terminal to answer it on.
	err := d.cosignSign(ctx, "cosign sign", key, req, "sign", "--yes", reference)
	if err != nil {
		return fmt.Errorf("publish: cosign sign %s: %w", reference, err)
	}
	return nil
}

// openKey decrypts the repository key, or returns nil when the box signs
// with KILN_COSIGN_KEY as before. Never falls back: with Keys set, a failure
// here is the publish's failure.
func (d *Docker) openKey(ctx context.Context, req ports.PublishRequest) (*signingkey.Key, error) {
	if d.Keys == nil {
		return nil, nil
	}
	key, err := d.Keys.Open(ctx, req.RepoDir, req.SHA)
	if err != nil {
		return nil, fmt.Errorf("publish: repository signing key: %w", err)
	}
	return key, nil
}

// cosignSign runs one cosign signing invocation, with retries.
//
// With a repository key, each attempt gets its own pipe on fd 3 holding the
// key, --key names it, and COSIGN_PASSWORD is set empty: the key's protection
// at rest is SOPS, and an inherited password meant for another key would make
// cosign fail to decrypt it. The pipe is the only way the key leaves kiln.
func (d *Docker) cosignSign(
	ctx context.Context, label string, key *signingkey.Key, req ports.PublishRequest, args ...string,
) error {
	return d.withRetry(ctx, label, func(ctx context.Context) error {
		c := execx.Cmd{
			Name: d.Cosign, Args: d.signingArgs(args...), Dir: req.RepoDir,
			Stdout: req.Output, Stderr: req.Output,
		}
		if key != nil {
			pipe, err := key.Pipe()
			if err != nil {
				return err
			}
			defer func() { _ = pipe.Close() }()
			c.Args = cosignSigning(signingkey.CosignKeyArg, d.SigningConfig, d.TrustedRoot, args...)
			c.ExtraFiles = []*os.File{pipe}
			c.Env = withEnv(os.Environ(), "COSIGN_PASSWORD", "")
		}
		_, err := d.Runner.Run(ctx, c)
		return err
	})
}

// withEnv returns environ with name set to value, replacing any value it had.
func withEnv(environ []string, name, value string) []string {
	out := make([]string, 0, len(environ)+1)
	for _, kv := range environ {
		if k, _, _ := strings.Cut(kv, "="); k == name {
			continue
		}
		out = append(out, kv)
	}
	return append(out, name+"="+value)
}

// withRetry wraps a transient-failure-prone step. Exponential backoff with
// jitter, bounded attempts; a genuinely broken registry still fails the run
// rather than looping.
func (d *Docker) withRetry(ctx context.Context, label string, fn func(context.Context) error) error {
	attempts := d.PushRetries
	if attempts <= 0 {
		attempts = 3
	}

	r := retry.New[struct{}](retry.Config{
		MaxAttempts:   attempts,
		InitialDelay:  2 * time.Second,
		MaxDelay:      20 * time.Second,
		Multiplier:    2,
		BackoffPolicy: retry.BackoffExponential,
		Jitter:        true,
		IsRetryable:   retryableRegistryError,
		OnRetry: func(attempt int, err error) {
			d.Log.Warn("retrying", "step", label, "attempt", attempt, "err", err)
		},
	})
	_, err := r.Execute(ctx, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, fn(ctx)
	})
	return err
}

// retryableRegistryError decides what is worth trying again.
//
// A missing binary and an authentication failure will fail identically every
// time, and retrying them just makes the operator wait longer for the same
// message. Everything else — a 5xx, a reset connection, a timeout — gets
// another go.
func retryableRegistryError(err error) bool {
	if err == nil {
		return false
	}
	var notFound *execx.NotFoundError
	if errors.As(err, &notFound) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, permanent := range []string{
		"unauthorized", "authentication required", "denied", "forbidden",
		"no such file or directory", "manifest unknown", "invalid reference",
	} {
		if strings.Contains(msg, permanent) {
			return false
		}
	}
	return true
}

// Dry plans without touching a registry. It backs KILN_DRY=1 and `kiln
// doctor`, and it deliberately reports Signed=false and a placeholder digest
// so nothing downstream can mistake a rehearsal for a real artifact.
type Dry struct{ Log ports.Logger }

// NewDry builds a dry publisher.
func NewDry(log ports.Logger) *Dry {
	if log == nil {
		log = obs.Discard()
	}
	return &Dry{Log: log}
}

// DryDigest is the placeholder a dry run reports instead of a real digest.
const DryDigest = "sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"

func (d *Dry) Publish(_ context.Context, req ports.PublishRequest) (ports.PublishResult, error) {
	if req.Artifact.Kind == config.KindBinaries {
		d.Log.Info("dry run: would release binaries",
			"from", req.Artifact.From, "config", req.Artifact.Config, "ref", req.Ref)
		return ports.PublishResult{
			Kind:      config.KindBinaries,
			Digest:    DryDigest,
			Reference: req.Ref,
			Signed:    false,
		}, nil
	}

	plan, err := BuildPlan(req.Artifact, req.SHA, req.Ref, true)
	if err != nil {
		return ports.PublishResult{}, err
	}
	d.Log.Info("dry run: would publish",
		"image", plan.Image, "tags", plan.Refs(), "sha", req.SHA)
	return ports.PublishResult{
		Kind:      config.KindImage,
		Digest:    DryDigest,
		Reference: plan.Image + "@" + DryDigest,
		Tags:      plan.Refs(),
		Signed:    false,
	}, nil
}
