package verify

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

const ghBuilder = "https://github.com/actions/runner/.github/workflows/docker-publish.yml@refs/heads/main"

// githubImage is an image GitHub Actions attested with
// actions/attest-build-provenance and never signed (#388).
func githubImage(t *testing.T) *execx.Fake {
	t.Helper()
	fake := execx.NewFake()
	fake.On("cosign verify ", execx.Response{ExitCode: 1, Stderr: "Error: no matching signatures exist"})
	fake.On("cosign verify-attestation", execx.Response{Stdout: `{"payloadType":"application/vnd.in-toto+json","payload":"` +
		base64.StdEncoding.EncodeToString([]byte(githubProvenance)) + `","signatures":[]}` + "\n"})
	return fake
}

func githubOptions(provenanceOnly bool) Options {
	return Options{
		Reference: ref, Identity: ghBuilder, Issuer: "https://token.actions.githubusercontent.com",
		AllowedBuilders: []string{ghBuilder}, ProvenanceOnly: provenanceOnly,
	}
}

// A policy with signature.provenanceOnly accepts an image that only carries
// an attestation: the image signature is reported as not required by the
// policy and is not asked for, and the chain verifies (#388).
func TestProvenanceOnlyDoesNotRequireAnImageSignature(t *testing.T) {
	fake := githubImage(t)
	report, err := New(fake).Verify(t.Context(), githubOptions(true))
	if err != nil {
		t.Fatalf("Verify: %v\n%s", err, report)
	}
	sig := link(report, "signature")
	if sig.Status != NotRequired || !strings.Contains(sig.Detail, "not required by the policy") {
		t.Errorf("signature = %s %q, want it not required by the policy", sig.Status, sig.Detail)
	}
	if n := fake.Count("cosign verify "); n != 0 {
		t.Errorf("asked cosign for an image signature %d times, which the policy does not require", n)
	}
	if !report.OK() {
		t.Errorf("OK = false, want a verified chain:\n%s", report)
	}
	// Only the source gate, which a GitHub-built image has none of, may be
	// left unchecked: a signature the policy does not require is not.
	for _, l := range report.Links {
		if l.Status != Pass && l.Status != NotRequired && l.Name != "source gate" {
			t.Errorf("link %s is %s, want it established", l.Name, l.Status)
		}
	}
	if only := (Report{Links: []Link{{"signature", NotRequired, ""}, {"provenance", Pass, ""}}}); !only.Complete() {
		t.Error("a signature the policy does not require leaves the chain incomplete")
	}
}

// Without the line a missing image signature stays a failure.
func TestWithoutProvenanceOnlyAMissingSignatureStillFails(t *testing.T) {
	report, err := New(githubImage(t)).Verify(t.Context(), githubOptions(false))
	if !errors.Is(err, ErrIncomplete) || link(report, "signature").Status != Fail {
		t.Fatalf("err = %v, signature = %s; want a failed signature", err, link(report, "signature").Status)
	}
}

// provenanceOnly drops only the image signature: the attestation's signer
// (identity and issuer) is still checked, and a mismatch fails the chain.
func TestProvenanceOnlyStillChecksTheAttestationsSigner(t *testing.T) {
	fake := githubImage(t)
	fake.On("cosign verify-attestation", execx.Response{ExitCode: 1,
		Stderr: "Error: no matching attestations: failed to verify certificate identity: no matching CertificateIdentity found"})
	report, err := New(fake).Verify(t.Context(), githubOptions(true))
	if !errors.Is(err, ErrIncomplete) || link(report, "provenance").Status != Fail {
		t.Fatalf("err = %v, provenance = %s; want the attestation's signer refused", err, link(report, "provenance").Status)
	}
	if call := fake.Find("cosign verify-attestation"); call == nil ||
		!strings.Contains(call.String(), "--certificate-identity "+ghBuilder) ||
		!strings.Contains(call.String(), "--certificate-oidc-issuer https://token.actions.githubusercontent.com") {
		t.Errorf("the attestation was not checked against the policy's identity and issuer: %v", call)
	}
}

// And the builder stays checked.
func TestProvenanceOnlyStillChecksTheBuilder(t *testing.T) {
	opts := githubOptions(true)
	opts.AllowedBuilders = []string{"https://github.com/someone/else/.github/workflows/release.yml@refs/heads/main"}
	report, err := New(githubImage(t)).Verify(t.Context(), opts)
	if !errors.Is(err, ErrIncomplete) || link(report, "builder").Status != Fail {
		t.Fatalf("err = %v, builder = %s; want the builder refused", err, link(report, "builder").Status)
	}
}
