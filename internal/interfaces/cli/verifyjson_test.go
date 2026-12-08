package cli

import (
	"encoding/json"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/attest"
	"go.klarlabs.de/kiln/internal/infrastructure/verify"
)

// A registrar that verifies before it registers — the handoff ADR 0002
// proposes — needs the release's source from the verified provenance, not
// from whoever asks: the repository and the ref, beside the commit.
func TestVerifyJSONCarriesTheVerifiedSource(t *testing.T) {
	stmt, err := attest.Build(ports.AttestInput{
		SubjectName: "ghcr.io/acme/app", SubjectDigest: "sha256:" +
			"1111111111111111111111111111111111111111111111111111111111111111",
		Repo: "acme/app", SHA: "c3f7aca23fa4bfa8d65b3741f46c509713cd618e", Ref: "refs/tags/v1.2.3",
		Event: "tag", ArtifactKind: "image", GateReproved: true,
		KilnVersion: "v0.11.0", InvocationID: "run-1", StartedOn: time.Unix(0, 0).UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	io, buf := captureIO()
	report := verify.Report{Reference: "ghcr.io/acme/app@sha256:1111", Statement: &stmt}
	_ = emitJSON(io, report, nil)

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, buf.String())
	}
	if got["sourceRef"] != "refs/tags/v1.2.3" {
		t.Errorf("sourceRef = %v", got["sourceRef"])
	}
	if got["sourceRepository"] == nil || got["sourceRepository"] == "" {
		t.Errorf("sourceRepository missing:\n%s", buf.String())
	}
	if got["sourceCommit"] != "c3f7aca23fa4bfa8d65b3741f46c509713cd618e" {
		t.Errorf("sourceCommit = %v", got["sourceCommit"])
	}
}
