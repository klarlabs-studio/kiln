package verify

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/attest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// savedImage writes the index.json `cosign save --dir` writes, listing the
// given manifest digests.
func savedImage(t *testing.T, digests ...string) string {
	t.Helper()
	dir := t.TempDir()
	var manifests []map[string]any
	for _, d := range digests {
		manifests = append(manifests, map[string]any{
			"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": d, "size": 1,
		})
	}
	raw, err := json.Marshal(map[string]any{"schemaVersion": 2, "manifests": manifests})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

const refDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// offline scripts cosign as it really behaves on a saved image: it verifies
// the signature and the provenance, which kiln's key signed, and finds no
// source summary, which warden signed and kiln attached as is.
func offline(t *testing.T, s attest.Statement) *execx.Fake {
	t.Helper()
	f := execx.NewFake()
	f.On("cosign verify-attestation", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		if i := slices.Index(c.Args, "--type"); i >= 0 && c.Args[i+1] != attest.CosignType {
			return execx.Result{}, &execx.ExitError{Cmd: c.String(), Code: 1, Stderr: "none of the attestations matched the predicate type"}
		}
		return execx.Result{Stdout: envelope(t, s)}, nil
	}})
	return f
}

// attachEnvelope adds an attestation manifest to a saved image whose one
// layer is the envelope, the way `cosign save` lays out what `cosign attach
// attestation` uploaded.
func attachEnvelope(t *testing.T, dir, env string) {
	t.Helper()
	blob := func(b []byte) string {
		sum := sha256.Sum256(b)
		d := hex.EncodeToString(sum[:])
		if err := os.MkdirAll(filepath.Join(dir, "blobs", "sha256"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "blobs", "sha256", d), b, 0o600); err != nil {
			t.Fatal(err)
		}
		return "sha256:" + d
	}
	layer := blob([]byte(strings.TrimSpace(env)))
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"layers": []any{map[string]any{"mediaType": "application/vnd.dsse.envelope.v1+json", "digest": layer}},
	})
	if err != nil {
		t.Fatal(err)
	}
	md := blob(manifest)
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index map[string]any
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	index["manifests"] = append(index["manifests"].([]any), map[string]any{
		"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": md,
		"annotations": map[string]string{"kind": "dev.cosignproject.cosign/atts"},
	})
	if raw, err = json.Marshal(index); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func bundled(dir string) Options {
	o := keyed()
	o.Bundle = dir
	o.TrustedRoot = "trusted_root.json"
	return o
}

func TestABundleVerifiesTheSavedImageAndNeverTheRegistry(t *testing.T) {
	dir := savedImage(t, refDigest)
	fake := offline(t, statement(t, nil))

	report, err := New(fake).Verify(t.Context(), bundled(dir))
	if err != nil {
		t.Fatalf("Verify: %v\n%s", err, report)
	}
	for _, name := range []string{"bundle", "signature", "provenance", "builder"} {
		if got := link(report, name); got.Status != Pass {
			t.Errorf("%s = %s (%s)", name, got.Status, got.Detail)
		}
	}
	for _, c := range fake.Calls() {
		if c.Name != "cosign" {
			continue
		}
		if !slices.Contains(c.Args, "--local-image") || c.Args[len(c.Args)-1] != dir {
			t.Errorf("cosign was not pointed at the saved image: %s", c.String())
		}
		if slices.Contains(c.Args, ref) || slices.Contains(c.Args, "download") {
			t.Errorf("an offline verification reached for the registry: %s", c.String())
		}
	}
}

// The saved copy must be the artifact named: a bundle of some other, signed
// image would otherwise verify in its place.
func TestABundleThatDoesNotHoldTheDigestIsRefused(t *testing.T) {
	dir := savedImage(t, "sha256:"+strings.Repeat("2", 64))
	fake := offline(t, statement(t, nil))

	report, err := New(fake).Verify(t.Context(), bundled(dir))
	if err == nil || link(report, "bundle").Status != Fail {
		t.Fatalf("err = %v, bundle = %+v", err, link(report, "bundle"))
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("cosign ran against the wrong image: %s", fake.Transcript())
	}
}

func TestABundleThatIsNotASavedImageIsRefused(t *testing.T) {
	report, err := New(offline(t, statement(t, nil))).Verify(t.Context(), bundled(t.TempDir()))
	if err == nil || !strings.Contains(link(report, "bundle").Detail, "cosign save") {
		t.Errorf("err = %v, bundle = %+v", err, link(report, "bundle"))
	}
}

// Offline means no network at all: without a pinned trusted root cosign
// would fetch the public one.
func TestABundleNeedsAPinnedTrustedRoot(t *testing.T) {
	o := bundled(savedImage(t, refDigest))
	o.TrustedRoot = ""
	fake := offline(t, statement(t, nil))

	report, err := New(fake).Verify(t.Context(), o)
	if err == nil || !strings.Contains(link(report, "bundle").Detail, "trusted root") {
		t.Errorf("err = %v, bundle = %+v", err, link(report, "bundle"))
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("cosign ran without a pinned root: %s", fake.Transcript())
	}
}

// The gate's signed summary comes out of the saved image too, and is still
// judged by the gate's key, not by whoever attached it.
func TestABundleReadsTheSourceSummaryFromTheSavedImage(t *testing.T) {
	priv, pub := gateKey(t)
	o := policyOpts(pub)
	o.Bundle = savedImage(t, refDigest)
	o.TrustedRoot = "trusted_root.json"
	attachEnvelope(t, o.Bundle, signedSummary(t, priv, commit, "PASSED", wardenLevels))
	fake := offline(t, statement(t, nil))

	report, err := New(fake).Verify(t.Context(), o)
	if err != nil {
		t.Fatalf("Verify: %v\n%s", err, report)
	}
	if got := link(report, "source gate"); got.Status != Pass {
		t.Errorf("source gate = %s (%s)", got.Status, got.Detail)
	}
	if !report.Complete() {
		t.Errorf("not complete:\n%s", report)
	}

	imposter, _ := gateKey(t)
	o.Bundle = savedImage(t, refDigest)
	attachEnvelope(t, o.Bundle, signedSummary(t, imposter, commit, "PASSED", wardenLevels))
	report, _ = New(offline(t, statement(t, nil))).Verify(t.Context(), o)
	if got := link(report, "source gate"); got.Status != Fail {
		t.Errorf("a summary the gate did not sign: source gate = %s (%s)", got.Status, got.Detail)
	}
}
