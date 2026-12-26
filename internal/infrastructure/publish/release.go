package publish

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/attest"
	"go.klarlabs.de/kiln/internal/infrastructure/cosignkey"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/verify"
)

// PublicKeyVar names the public key a box that signs with KILN_COSIGN_KEY
// proves its own images with (#374). It is never derived from the signing
// key: a key file would need its password, and a k8s:// key its secret.
const PublicKeyVar = "KILN_COSIGN_PUBLIC_KEY"

// ProofKey is the public key a box proves its own signatures with: the
// repository key's committed public half, pinned by the operator's
// fingerprints (ADR 0012), or a public key file. Neither: nothing the box
// published can be proven, and a keyless signature never can be.
type ProofKey struct {
	// CommitPath is the repository key's public half, read at the tagged
	// commit, e.g. .kiln/signing/cosign.pub.
	CommitPath string
	// Fingerprints pin which public keys the box may use
	// (KILN_SIGNING_KEY_FINGERPRINT).
	Fingerprints []string
	// File is KILN_COSIGN_PUBLIC_KEY.
	File string
}

// Release reads what a tag's release already published, so one that
// stopped halfway is completed without moving a published digest (#374).
type Release struct {
	Runner      execx.Runner
	Docker      string
	Cosign      string
	TrustedRoot string
	// SigningKey is KILN_COSIGN_KEY, held only to say what the box signs
	// with; it is never read here.
	SigningKey string
	Key        ProofKey
}

// releaseTags are the tags an image of a tag's release carries, the version
// tag first: every one the plan gives it but latest, which a newer release
// may have moved on and a completion never moves back.
func releaseTags(req ports.PublishRequest) ([]string, error) {
	plan, err := BuildPlan(req.Artifact, req.SHA, req.Ref, true)
	if err != nil {
		return nil, err
	}
	var version, rest []string
	for _, t := range plan.MovingTags {
		if strings.HasSuffix(t, ":latest") {
			continue
		}
		version = append(version, t)
	}
	rest = append(rest, plan.SHATag)
	if len(version) == 0 {
		return rest, nil
	}
	return append(version, rest...), nil
}

// Inspect says what the registry holds for the request's image. A registry
// it cannot read is an error, never absent.
func (g *Release) Inspect(ctx context.Context, req ports.PublishRequest) (ports.PublishedImage, error) {
	tags, err := releaseTags(req)
	if err != nil {
		return ports.PublishedImage{}, err
	}
	digest, found, err := g.resolve(ctx, tags[0])
	if err != nil || !found {
		return ports.PublishedImage{}, err
	}
	got := ports.PublishedImage{State: ports.ImageHalf, Digest: digest, Tags: []string{tags[0]}}
	for _, t := range tags[1:] {
		d, ok, err := g.resolve(ctx, t)
		switch {
		case err != nil:
			return ports.PublishedImage{}, err
		case !ok:
			got.Why = fmt.Sprintf("%s is missing", tagName(t))
			return got, nil
		case d != digest:
			got.Why = fmt.Sprintf("%s names %s, not %s's %s", tagName(t), d, tagName(tags[0]), digest)
			return got, nil
		}
		got.Tags = append(got.Tags, t)
	}
	key, done, err := g.publicKey(ctx, req)
	if err != nil {
		got.Why = err.Error()
		return got, nil
	}
	defer done()
	stmt, err := verify.New(g.Runner).WithCosign(g.Cosign).Proof(ctx, req.Artifact.Image+"@"+digest, key, g.TrustedRoot)
	if err != nil {
		got.Why = err.Error()
		return got, nil
	}
	if why := mismatch(stmt, req, digest); why != "" {
		got.Why = why
		return got, nil
	}
	got.State, got.Why = ports.ImageComplete, ""
	got.Builder = stmt.Predicate.RunDetails.Builder.ID
	return got, nil
}

// Unchanged says whether every release tag but latest still names digest.
func (g *Release) Unchanged(ctx context.Context, req ports.PublishRequest, digest string) error {
	tags, err := releaseTags(req)
	if err != nil {
		return err
	}
	for _, t := range tags {
		d, ok, err := g.resolve(ctx, t)
		switch {
		case err != nil:
			return err
		case !ok:
			return fmt.Errorf("%s is gone", t)
		case d != digest:
			return fmt.Errorf("%s names %s now", t, d)
		}
	}
	return nil
}

// Confirm verifies an image this run just signed and attested with the
// configured public key, so a public key that is not the signing key's pair
// shows in the first release, not in the next completion. With no public
// key configured there is nothing to confirm with.
func (g *Release) Confirm(ctx context.Context, req ports.PublishRequest, reference string) error {
	if g.Key.File == "" && g.Key.CommitPath == "" {
		return nil
	}
	key, done, err := g.publicKey(ctx, req)
	if err != nil {
		return fmt.Errorf("publish: %s was signed, but cannot be verified: %w", reference, err)
	}
	defer done()
	if _, err := verify.New(g.Runner).WithCosign(g.Cosign).Proof(ctx, reference, key, g.TrustedRoot); err != nil {
		return fmt.Errorf("publish: %s was signed, but the box's public key (%s) does not verify it, "+
			"so the key pair does not match: %w", reference, g.keyName(), err)
	}
	return nil
}

func (g *Release) keyName() string {
	if g.Key.File != "" {
		return PublicKeyVar + "=" + g.Key.File
	}
	return g.Key.CommitPath + ", pinned by " + signingkey.VarKeyFingerprint
}

// publicKey is the path of the public key to verify with, and what to do
// when done with it.
func (g *Release) publicKey(ctx context.Context, req ports.PublishRequest) (string, func(), error) {
	switch {
	case g.Key.File != "":
		return g.Key.File, func() {}, nil
	case g.Key.CommitPath != "":
		return g.committedKey(ctx, req)
	}
	how := "it signs with " + PublicKeyVar + " unset"
	if strings.TrimSpace(g.SigningKey) == "" {
		how = "it signs keyless, which a box cannot prove"
	}
	return "", nil, fmt.Errorf("this box has no public key to prove a published image with (%s); "+
		"set %s to the signing key's public key", how, PublicKeyVar)
}

// committedKey reads the repository key's public half at the tagged commit
// and accepts it only if the operator's fingerprints name it.
func (g *Release) committedKey(ctx context.Context, req ports.PublishRequest) (string, func(), error) {
	res, err := g.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"cat-file", "blob", req.SHA + ":" + g.Key.CommitPath}, Dir: req.RepoDir,
	})
	if err != nil {
		return "", nil, fmt.Errorf("the commit's %s cannot be read: %w", g.Key.CommitPath, err)
	}
	fp, err := cosignkey.Fingerprint([]byte(res.Stdout))
	if err != nil {
		return "", nil, fmt.Errorf("the commit's %s is not a public key: %w", g.Key.CommitPath, err)
	}
	if !slices.Contains(g.Key.Fingerprints, fp) {
		return "", nil, fmt.Errorf("the commit's %s is %s, which %s does not pin",
			g.Key.CommitPath, fp, signingkey.VarKeyFingerprint)
	}
	f, err := os.CreateTemp("", "kiln-pub-*.pem")
	if err != nil {
		return "", nil, err
	}
	name := f.Name()
	done := func() { _ = os.Remove(name) }
	if _, err := f.WriteString(res.Stdout); err != nil {
		_ = f.Close()
		done()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		done()
		return "", nil, err
	}
	return name, done, nil
}

// mismatch says what makes a verified statement not this release's image,
// or "". Builder decides nothing: a release run by hand with the same key is
// this release's too.
func mismatch(stmt attest.Statement, req ports.PublishRequest, digest string) string {
	ext := stmt.Predicate.BuildDefinition.ExternalParameters
	_, hex, _ := strings.Cut(digest, ":")
	switch {
	case len(stmt.Subject) != 1 || stmt.Subject[0].Digest["sha256"] != hex:
		return "its attestation's subject is not " + digest
	case stmt.Subject[0].Name != req.Artifact.Image:
		return fmt.Sprintf("its attestation is about %s, not %s", stmt.Subject[0].Name, req.Artifact.Image)
	case ext.Repository != attest.RepoURI(req.Provenance.Repo):
		return fmt.Sprintf("its attestation names repository %s, not %s", noneIfEmpty(ext.Repository), attest.RepoURI(req.Provenance.Repo))
	case ext.SourceRef() != req.Ref:
		return fmt.Sprintf("its attestation names %s, not %s", noneIfEmpty(ext.SourceRef()), req.Ref)
	case stmt.SourceCommit() != req.SHA:
		return fmt.Sprintf("its attestation names commit %s, not %s", noneIfEmpty(stmt.SourceCommit()), req.SHA)
	case ext.PlanEntry == "":
		return "its attestation names no plan entry (kiln 0.15 or earlier built it), so it cannot prove this tag's plan built it"
	case ext.PlanEntry != req.Artifact.EntryDigest():
		return fmt.Sprintf("its attestation names another plan entry (%s, not %s): another plan built it",
			ext.PlanEntry, req.Artifact.EntryDigest())
	}
	return ""
}

func noneIfEmpty(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// resolve is the digest a tag names; found is false only when the registry
// says the tag does not exist.
func (g *Release) resolve(ctx context.Context, ref string) (string, bool, error) {
	res, err := g.Runner.Run(ctx, execx.Cmd{
		Name: g.Docker, Args: []string{"buildx", "imagetools", "inspect", "--format", "{{.Manifest.Digest}}", ref},
	})
	if err != nil {
		var exit *execx.ExitError
		if errors.As(err, &exit) && tagNotFound(exit.Stderr, ref) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read %s: %w", ref, err)
	}
	d := strings.TrimSpace(res.Stdout)
	if !strings.HasPrefix(d, "sha256:") || len(d) != len("sha256:")+64 {
		return "", false, fmt.Errorf("read %s: %q is not a digest", ref, d)
	}
	return d, true, nil
}

// tagNotFound is the registry's answer that ref does not exist: buildx's
// "<ref>: not found", or the registry's MANIFEST_UNKNOWN or NAME_UNKNOWN.
// Absent means the release publishes the image and moves its tag, so any
// other message, a credential helper or a proxy "not found" included, is a
// registry that cannot be read (#374 review).
func tagNotFound(stderr, ref string) bool {
	s := strings.ToLower(strings.TrimSpace(stderr))
	return strings.HasSuffix(s, " "+strings.ToLower(ref)+": not found") ||
		strings.Contains(s, "manifest_unknown") || strings.Contains(s, "name_unknown")
}

func tagName(ref string) string {
	if i := strings.LastIndex(ref, ":"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}
