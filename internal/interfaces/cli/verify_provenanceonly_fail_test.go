package cli

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	poRef      = "ghcr.io/actions/actions-runner@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300"
	poWorkflow = "https://github.com/actions/runner/.github/workflows/docker-publish.yml@refs/heads/main"
)

// poStatement is attest-build-provenance's shape, built by builder.
func poStatement(builder string) string {
	return `{"_type":"https://in-toto.io/Statement/v1",` +
		`"subject":[{"name":"ghcr.io/actions/actions-runner","digest":{"sha256":"6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300"}}],` +
		`"predicateType":"https://slsa.dev/provenance/v1","predicate":{"buildDefinition":{"buildType":"https://actions.github.io/buildtypes/workflow/v1",` +
		`"externalParameters":{"workflow":{"ref":"refs/heads/main","repository":"https://github.com/actions/runner","path":".github/workflows/docker-publish.yml"}},` +
		`"resolvedDependencies":[{"uri":"git+https://github.com/actions/runner@refs/heads/main","digest":{"gitCommit":"8cfa104ed2d3bd0f2f2a1b8a5d5a0d1e4d2f3a11"}}]},` +
		`"runDetails":{"builder":{"id":"` + builder + `"}}}}`
}

// A policy with signature.provenanceOnly drops only the image signature
// (#388 review): an image with no attestation, one signed by another
// identity, or one made by another builder fails, exit 2, with that link
// FAIL and verified false in --json; never incomplete, never skipped.
func TestProvenanceOnlyFailuresAreFailures(t *testing.T) {
	envelope := func(builder string) string {
		return `{"payloadType":"application/vnd.in-toto+json","payload":"` +
			base64.StdEncoding.EncodeToString([]byte(poStatement(builder))) + `","signatures":[]}`
	}
	for _, tc := range []struct {
		name, attestation, link string
	}{
		{"no attestation", `echo 'Error: no matching attestations: none found' >&2; exit 1`, "provenance"},
		{"another signer", `echo 'Error: no matching attestations: failed to verify certificate identity: no matching CertificateIdentity found' >&2; exit 1`, "provenance"},
		{"another builder", `echo '` + envelope("https://github.com/someone/else/.github/workflows/release.yml@refs/heads/main") + `'`, "builder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			policyFile := filepath.Join(dir, "policy.yaml")
			body := "apiVersion: kiln.klarlabs.de/v1\nkind: VerificationPolicy\nsignature:\n  identity: " + poWorkflow +
				"\n  issuer: https://token.actions.githubusercontent.com\n  provenanceOnly: true\nprovenance:\n  builders: [" + poWorkflow + "]\n"
			if err := os.WriteFile(policyFile, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			fakeBin(t, "cosign", `case "$1" in
verify-attestation) `+tc.attestation+` ;;
verify) echo 'Error: no matching signatures exist' >&2; exit 1 ;;
*) exit 0 ;;
esac`)

			out, _, code := capture(t, "verify", "--policy", policyFile, poRef)
			if code != 2 {
				t.Errorf("exit %d, want 2:\n%s", code, out)
			}
			for _, l := range strings.Split(out, "\n") {
				if f := strings.Fields(l); len(f) > 1 && f[1] == tc.link && f[0] != "FAIL" {
					t.Errorf("%s reported as %q, want FAIL:\n%s", tc.link, f[0], out)
				}
			}
			if strings.Contains(out, "chain verified") {
				t.Errorf("the chain was reported verified:\n%s", out)
			}

			jsonOut, _, code := capture(t, "verify", "--json", "--policy", policyFile, poRef)
			if code != 2 {
				t.Errorf("--json: exit %d, want 2", code)
			}
			var got jsonReport
			if err := json.Unmarshal([]byte(jsonOut), &got); err != nil {
				t.Fatalf("--json is not JSON: %v\n%s", err, jsonOut)
			}
			if got.Verified || got.Complete {
				t.Errorf("--json: verified %v, complete %v; want both false", got.Verified, got.Complete)
			}
			found := false
			for _, l := range got.Links {
				if l.Name == tc.link {
					found = true
					if l.Status != "FAIL" {
						t.Errorf("--json: %s is %q, want FAIL", tc.link, l.Status)
					}
				}
			}
			if !found {
				t.Errorf("--json: no %s link:\n%s", tc.link, jsonOut)
			}
		})
	}
}
