package verify

import (
	"encoding/base64"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// githubProvenance is the shape actions/attest-build-provenance writes, trimmed
// to the fields the walk reads. Taken from ghcr.io/actions/actions-runner on
// 2026-12-07.
const githubProvenance = `{"_type":"https://in-toto.io/Statement/v1",
"subject":[{"name":"ghcr.io/actions/actions-runner","digest":{"sha256":"6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300"}}],
"predicateType":"https://slsa.dev/provenance/v1",
"predicate":{"buildDefinition":{"buildType":"https://actions.github.io/buildtypes/workflow/v1",
"externalParameters":{"workflow":{"ref":"refs/heads/main","repository":"https://github.com/actions/runner","path":".github/workflows/docker-publish.yml"}},
"resolvedDependencies":[{"uri":"git+https://github.com/actions/runner@refs/heads/main","digest":{"gitCommit":"8cfa104ed2d3bd0f2f2a1b8a5d5a0d1e4d2f3a11"}}]},
"runDetails":{"builder":{"id":"https://github.com/actions/runner/.github/workflows/docker-publish.yml@refs/heads/main"}}}}`

// An artifact kiln did not build is verified with the same command and the
// same report — that is the point of --policy — so the report has to read
// right for it: the ref GitHub records, and no talk of a kiln gate claim the
// provenance cannot carry.
func TestAGitHubActionsProvenanceReadsRight(t *testing.T) {
	fake := execx.NewFake()
	line := `{"payloadType":"application/vnd.in-toto+json","payload":"` +
		base64.StdEncoding.EncodeToString([]byte(githubProvenance)) + `","signatures":[]}` + "\n"
	fake.On("cosign verify-attestation", execx.Response{Stdout: line})

	builder := "https://github.com/actions/runner/.github/workflows/docker-publish.yml@refs/heads/main"
	report, err := New(fake).Verify(t.Context(), Options{
		Reference: ref, Identity: builder, Issuer: "https://token.actions.githubusercontent.com",
		AllowedBuilders: []string{builder},
	})
	if err != nil {
		t.Fatalf("Verify: %v\n%s", err, report)
	}
	if got := link(report, "provenance"); !strings.Contains(got.Detail, "refs/heads/main") {
		t.Errorf("provenance = %q, want the workflow's ref", got.Detail)
	}
	src := link(report, "source gate")
	if src.Status != Unknown {
		t.Errorf("source gate = %s", src.Status)
	}
	if strings.Contains(src.Detail, "provenance claims") || !strings.Contains(src.Detail, "source.keys") {
		t.Errorf("source gate detail = %q, want it to say what would check the commit", src.Detail)
	}
}

// An attestation with no builder id was refused as "built by an unrecorded
// ref": the placeholder for a missing ref, reused for every missing field.
// A refusal that names the wrong thing sends the reader looking for a ref.
func TestAMissingBuilderIsCalledAMissingBuilder(t *testing.T) {
	fake := healthy(t, statement(t, nil))
	stmt := statement(t, nil)
	stmt.Predicate.RunDetails.Builder.ID = ""
	fake.On("cosign verify-attestation", execx.Response{Stdout: envelope(t, stmt)})

	opts := keyed()
	opts.AllowedBuilders = []string{"https://github.com/klarlabs-studio/kiln@"}
	report, _ := New(fake).Verify(t.Context(), opts)
	got := link(report, "builder")
	if got.Status != Fail || strings.Contains(got.Detail, "ref") || !strings.Contains(got.Detail, "no builder") {
		t.Errorf("builder = %s %q", got.Status, got.Detail)
	}
}
