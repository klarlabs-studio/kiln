package publish

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/attest"
	"go.klarlabs.de/kiln/internal/infrastructure/cosignkey"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

const (
	relSHA    = "0123456789abcdef0123456789abcdef01234567"
	relImage  = "ghcr.io/example/api"
	relRef    = "refs/tags/v1.2.3"
	relDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	relOther  = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func relRequest() ports.PublishRequest {
	return ports.PublishRequest{
		RepoDir: "/clone", SHA: relSHA, Ref: relRef,
		Artifact:   config.Artifact{Kind: config.KindImage, Image: relImage, Tags: []config.Tag{config.TagSHA, config.TagSemver, config.TagLatest}},
		Provenance: ports.AttestInput{Repo: "example/app"},
	}
}

// attestation is cosign verify-attestation's output for a kiln statement
// about relDigest, changed by edit.
func attestation(t *testing.T, edit func(*ports.AttestInput)) string {
	t.Helper()
	in := ports.AttestInput{
		SubjectName: relImage, SubjectDigest: relDigest, Repo: "example/app", SHA: relSHA, Ref: relRef,
		Event: "tag", ArtifactKind: "image", KilnVersion: "0.16.0",
		PlanEntry: relRequest().Artifact.EntryDigest(),
	}
	if edit != nil {
		edit(&in)
	}
	stmt, err := attest.Build(in)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(stmt)
	if err != nil {
		t.Fatal(err)
	}
	env, _ := json.Marshal(map[string]string{"payloadType": "application/vnd.in-toto+json", "payload": base64.StdEncoding.EncodeToString(raw)})
	return string(env) + "\n"
}

// registryFake answers imagetools by tag from tags (a missing tag is the
// registry's not found), and cosign verify and verify-attestation as set.
func registryFake(t *testing.T, tags map[string]string, statement string, sigErr bool) *execx.Fake {
	t.Helper()
	f := execx.NewFake()
	f.On("docker buildx imagetools inspect", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		ref := c.Args[len(c.Args)-1]
		if d, ok := tags[ref]; ok {
			return execx.Result{Stdout: d + "\n"}, nil
		}
		return execx.Result{}, &execx.ExitError{Code: 1, Stderr: "ERROR: " + ref + ": not found"}
	}})
	if sigErr {
		f.On("cosign verify ", execx.Response{ExitCode: 1, Stderr: "Error: no matching signatures"})
	}
	f.On("cosign verify-attestation", execx.Response{Stdout: statement})
	return f
}

func publicKeyFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cosign.pub")
	if err := os.WriteFile(p, []byte("-----BEGIN PUBLIC KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func allTags() map[string]string {
	d := relDigest
	return map[string]string{
		relImage + ":sha-0123456": d, relImage + ":v1.2.3": d, relImage + ":latest": d,
	}
}

// What a tag's release already holds for one image (#374): nothing, the
// image with all its proof, or less; the proof is the box's own public key
// over the signature and an attestation naming this repository, tag, commit
// and image.
func TestReleaseInspectTellsAbsentCompleteAndHalf(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tags  map[string]string
		stmt  func(*ports.AttestInput)
		noSig bool
		state ports.ImageState
		why   string
	}{
		{name: "absent", tags: map[string]string{}, state: ports.ImageAbsent},
		{name: "only the sha tag, from a push of the commit", tags: map[string]string{relImage + ":sha-0123456": relOther},
			state: ports.ImageAbsent},
		{name: "complete", tags: allTags(), state: ports.ImageComplete},
		{name: "latest moved on by a newer release", state: ports.ImageComplete,
			tags: map[string]string{relImage + ":sha-0123456": relDigest, relImage + ":v1.2.3": relDigest, relImage + ":latest": relOther}},
		{name: "a builder other than kiln is reported, not refused", tags: allTags(), state: ports.ImageComplete,
			stmt: func(in *ports.AttestInput) { in.BuilderID = "https://example.com/ci" }},
		{name: "the sha tag names another digest", state: ports.ImageHalf, why: "sha-0123456 names " + relOther,
			tags: map[string]string{relImage + ":sha-0123456": relOther, relImage + ":v1.2.3": relDigest}},
		{name: "the sha tag missing", state: ports.ImageHalf, why: "sha-0123456 is missing",
			tags: map[string]string{relImage + ":v1.2.3": relDigest}},
		{name: "no signature", tags: allTags(), noSig: true, state: ports.ImageHalf, why: "no matching signatures"},
		{name: "another commit", tags: allTags(), state: ports.ImageHalf, why: "commit",
			stmt: func(in *ports.AttestInput) { in.SHA = strings.Repeat("f", 40) }},
		{name: "another repository", tags: allTags(), state: ports.ImageHalf, why: "repository",
			stmt: func(in *ports.AttestInput) { in.Repo = "someone/else" }},
		{name: "another ref", tags: allTags(), state: ports.ImageHalf, why: "refs/heads/main",
			stmt: func(in *ports.AttestInput) { in.Ref = "refs/heads/main" }},
		{name: "another image", tags: allTags(), state: ports.ImageHalf, why: "ghcr.io/example/web",
			stmt: func(in *ports.AttestInput) { in.SubjectName = "ghcr.io/example/web" }},
		{name: "another digest", tags: allTags(), state: ports.ImageHalf, why: "subject",
			stmt: func(in *ports.AttestInput) { in.SubjectDigest = relOther }},
		{name: "built by kiln 0.15 or earlier: no plan entry", tags: allTags(), state: ports.ImageHalf,
			why: "names no plan entry", stmt: func(in *ports.AttestInput) { in.PlanEntry = "" }},
		{name: "built from another plan entry", tags: allTags(), state: ports.ImageHalf, why: "another plan entry",
			stmt: func(in *ports.AttestInput) {
				old := relRequest().Artifact
				old.Dockerfile = "Dockerfile.migrate"
				in.PlanEntry = old.EntryDigest()
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := registryFake(t, tc.tags, attestation(t, tc.stmt), tc.noSig)
			g := &Release{Runner: f, Docker: "docker", Cosign: "cosign", Key: ProofKey{File: publicKeyFile(t)}}
			got, err := g.Inspect(t.Context(), relRequest())
			if err != nil {
				t.Fatalf("Inspect: %v", err)
			}
			if got.State != tc.state || !strings.Contains(got.Why, tc.why) {
				t.Fatalf("got %+v, want state %d, why containing %q", got, tc.state, tc.why)
			}
			if tc.state != ports.ImageAbsent && got.Digest != relDigest {
				t.Errorf("Digest = %q, want the version tag's", got.Digest)
			}
			if tc.state == ports.ImageComplete && tc.stmt != nil && got.Builder != "https://example.com/ci" {
				t.Errorf("Builder = %q, want the attestation's", got.Builder)
			}
		})
	}
}

// A registry that cannot be read is an error, never absent.
func TestReleaseInspectOfAnUnreadableRegistryIsAnError(t *testing.T) {
	f := execx.NewFake().On("docker buildx imagetools inspect", execx.Response{ExitCode: 1, Stderr: "ERROR: dial tcp: i/o timeout"})
	g := &Release{Runner: f, Docker: "docker", Cosign: "cosign", Key: ProofKey{File: publicKeyFile(t)}}
	if got, err := g.Inspect(t.Context(), relRequest()); err == nil || !strings.Contains(err.Error(), "i/o timeout") {
		t.Fatalf("Inspect = %+v, %v; want the registry's error", got, err)
	}
}

// Without a public key to prove it with, a found version tag cannot be
// proven: half, saying how to give the box one. No private key or k8s
// secret is read to find a public key.
func TestReleaseWithoutAPublicKeyCannotProveAFoundTag(t *testing.T) {
	f := registryFake(t, allTags(), attestation(t, nil), false)
	g := &Release{Runner: f, Docker: "docker", Cosign: "cosign", SigningKey: "k8s://signing/cosign-key"}
	got, err := g.Inspect(t.Context(), relRequest())
	if err != nil {
		t.Fatal(err)
	}
	if got.State != ports.ImageHalf || !strings.Contains(got.Why, PublicKeyVar) {
		t.Fatalf("got %+v, want half, naming %s", got, PublicKeyVar)
	}
	for _, l := range f.Lines() {
		if strings.Contains(l, "k8s://") || strings.Contains(l, "public-key") {
			t.Errorf("ran %q: the signing key was read to find a public key", l)
		}
	}
}

// With a k8s:// signing key and the public key's path set, only that path
// is verified with: the secret is never read.
func TestReleaseWithAK8sKeyVerifiesWithThePublicKeyFileOnly(t *testing.T) {
	f := registryFake(t, allTags(), attestation(t, nil), false)
	pub := publicKeyFile(t)
	g := &Release{Runner: f, Docker: "docker", Cosign: "cosign", SigningKey: "k8s://signing/cosign-key", Key: ProofKey{File: pub}}
	got, err := g.Inspect(t.Context(), relRequest())
	if err != nil || got.State != ports.ImageComplete {
		t.Fatalf("got %+v, %v; want complete", got, err)
	}
	for _, l := range f.Lines() {
		if strings.Contains(l, "k8s://") {
			t.Errorf("ran %q: the k8s secret was read", l)
		}
		if strings.HasPrefix(l, "cosign verify") && !strings.Contains(l, "--key "+pub) {
			t.Errorf("ran %q, want --key %s", l, pub)
		}
	}
}

// A repository key proves with the cosign.pub committed beside it, only
// when the operator's fingerprint names it.
func TestReleaseWithARepositoryKeyUsesTheCommittedPublicKeyIfPinned(t *testing.T) {
	_, pub, err := cosignkey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	fp, err := cosignkey.Fingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		pinned []string
		state  ports.ImageState
		why    string
	}{
		{name: "pinned", pinned: []string{fp}, state: ports.ImageComplete},
		{name: "not pinned", pinned: []string{"sha256:" + strings.Repeat("0", 64)}, state: ports.ImageHalf, why: "KILN_SIGNING_KEY_FINGERPRINT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := registryFake(t, allTags(), attestation(t, nil), false)
			f.On("git cat-file blob "+relSHA+":.kiln/signing/cosign.pub", execx.Response{Stdout: string(pub)})
			g := &Release{Runner: f, Docker: "docker", Cosign: "cosign",
				Key: ProofKey{CommitPath: ".kiln/signing/cosign.pub", Fingerprints: tc.pinned}}
			got, err := g.Inspect(t.Context(), relRequest())
			if err != nil {
				t.Fatal(err)
			}
			if got.State != tc.state || !strings.Contains(got.Why, tc.why) {
				t.Fatalf("got %+v, want state %d, why containing %q", got, tc.state, tc.why)
			}
		})
	}
}

// At the end of a run, a reused image's tags must still name the digest
// that was verified; latest is not one of them.
func TestReleaseUnchanged(t *testing.T) {
	g := &Release{Runner: registryFake(t, allTags(), "", false), Docker: "docker", Cosign: "cosign"}
	if err := g.Unchanged(t.Context(), relRequest(), relDigest); err != nil {
		t.Errorf("Unchanged: %v", err)
	}
	moved := allTags()
	moved[relImage+":v1.2.3"] = relOther
	g.Runner = registryFake(t, moved, "", false)
	if err := g.Unchanged(t.Context(), relRequest(), relDigest); err == nil || !strings.Contains(err.Error(), "v1.2.3") {
		t.Errorf("Unchanged = %v, want the moved tag named", err)
	}
	latest := allTags()
	latest[relImage+":latest"] = relOther
	g.Runner = registryFake(t, latest, "", false)
	if err := g.Unchanged(t.Context(), relRequest(), relDigest); err != nil {
		t.Errorf("Unchanged = %v: latest moving on is not a change of this release", err)
	}
}

// After a new image is signed with the private key, it is verified once
// with the configured public key: a pair that does not match shows in the
// first release, not in the next completion.
func TestReleaseConfirmFindsAMismatchedPair(t *testing.T) {
	g := &Release{Runner: registryFake(t, allTags(), attestation(t, nil), true), Docker: "docker", Cosign: "cosign",
		Key: ProofKey{File: publicKeyFile(t)}}
	if err := g.Confirm(t.Context(), relRequest(), relImage+"@"+relDigest); err == nil || !strings.Contains(err.Error(), PublicKeyVar) {
		t.Errorf("Confirm = %v, want the mismatch named with %s", err, PublicKeyVar)
	}
	g.Runner = registryFake(t, allTags(), attestation(t, nil), false)
	if err := g.Confirm(t.Context(), relRequest(), relImage+"@"+relDigest); err != nil {
		t.Errorf("Confirm: %v", err)
	}
	none := &Release{Runner: execx.NewFake(), Docker: "docker", Cosign: "cosign"}
	if err := none.Confirm(t.Context(), relRequest(), relImage+"@"+relDigest); err != nil {
		t.Errorf("Confirm with no public key = %v, want nothing checked", err)
	}
}

// Absent means "publish it and move the tag", so only the registry's own
// answer about the asked reference counts as absent (#374 review): buildx's
// "<ref>: not found", or the registry's MANIFEST_UNKNOWN or NAME_UNKNOWN.
// Anything else that happens to end in "not found" is a registry that
// cannot be read.
func TestOnlyTheRegistrysAnswerAboutTheAskedTagIsAbsent(t *testing.T) {
	ref := relImage + ":v1.2.3"
	for _, tc := range []struct {
		name   string
		stderr string
		absent bool
	}{
		{"buildx names the tag", "ERROR: " + ref + ": not found", true},
		{"manifest unknown", "ERROR: failed to resolve: GET https://ghcr.io/v2/example/api/manifests/v1.2.3: MANIFEST_UNKNOWN: manifest unknown", true},
		{"name unknown", "ERROR: GET https://ghcr.io/v2/example/api/manifests/v1.2.3: NAME_UNKNOWN: repository name not known to registry", true},
		{"another reference not found", "ERROR: ghcr.io/example/web:v1.2.3: not found", false},
		{"a credential helper not found", "ERROR: error getting credentials - err: exec: \"docker-credential-desktop\": executable file not found in $PATH, out: ``: not found", false},
		{"a proxy not found", "ERROR: failed to do request: Head \"https://ghcr.io/v2/example/api/manifests/v1.2.3\": proxyconnect tcp: dial tcp proxy.internal:3128: lookup proxy.internal: not found", false},
		{"denied", "ERROR: unexpected status from HEAD request: 403 Forbidden", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tagNotFound(tc.stderr, ref); got != tc.absent {
				t.Errorf("tagNotFound(%q) = %v, want %v", tc.stderr, got, tc.absent)
			}
		})
	}
}
