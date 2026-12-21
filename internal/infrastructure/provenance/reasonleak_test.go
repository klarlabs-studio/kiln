package provenance

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// leaky is a command that failed printing a token, as execx reports one.
var leaky = execx.Response{ExitCode: 1, Stderr: "fatal: Authorization: Bearer SECRETTOKEN"}

// failingBasis is a basis whose git command failed printing a token.
func failingBasis(context.Context, string, string, string, string, bool, string) (Basis, error) {
	return Basis{}, fmt.Errorf("fetch the watched branch: %w",
		&execx.ExitError{Cmd: "git fetch origin main", Code: 128, Stderr: "fatal: Authorization: Bearer SECRETTOKEN"})
}

// No reason a proof key gives carries a command's output (#307): a reason is
// the prove check's summary once the gate passes, and the attestation's.
func TestNoProofKeyReasonCarriesACommandsOutput(t *testing.T) {
	for name, verify := range map[string]func() ports.ProvenanceResult{
		"tree: verify failed with no verdict": func() ports.ProvenanceResult {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp}).
				On("warden verify --commit", leaky)
			return treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
		},
		"tree: verify failed with a verdict": func() ports.ProvenanceResult {
			r := leaky
			r.Stdout = reused(headSHA)
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp}).
				On("warden verify --commit", r)
			return treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
		},
		"tree: the basis failed": func() ports.ProvenanceResult {
			fake := execx.NewFake().On("warden verify -h", execx.Response{ExitCode: 2, Stderr: treeHelp})
			w := treeWarden(fake, "KEY1")
			w.basis = failingBasis
			return w.Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, "", "origin", "main", "")
		},
		"equivalent: verify failed with no verdict": func() ports.ProvenanceResult {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp}).
				On("warden verify --commit", leaky)
			return equivalentWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main")
		},
		"equivalent: verify failed with a verdict": func() ports.ProvenanceResult {
			r := leaky
			r.Stdout = lent(mergeResult)
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp}).
				On("warden verify --commit", r)
			return equivalentWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main")
		},
		"equivalent: the basis failed": func() ports.ProvenanceResult {
			fake := execx.NewFake().On("warden verify -h", execx.Response{ExitCode: 2, Stderr: equivalentHelp})
			w := equivalentWarden(fake, "KEY1")
			w.basis = failingBasis
			return w.Verify(t.Context(), "/repo", mergeSHA, nil, "", "origin", "main")
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := verify()
			if got.Skip() {
				t.Fatalf("verdict = %+v, want a re-prove", got)
			}
			if strings.Contains(got.Reason, "SECRETTOKEN") {
				t.Errorf("the reason carries the command's output: %s", got.Reason)
			}
		})
	}
}

// warden attest's failure reaches the publish check (#307). What attest
// printed is kept once, in the command's error, where the check leaves it
// out, and not again after it as plain text no summary can reach.
func TestAFailedAttestationKeepsItsOutputOutOfThePublishCheck(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "signed: a note", sha)
	note := box.Git("notes", "--ref=warden", "list", sha)

	_, err := NewWarden(&wardenSummarising{attestFails: true}, "warden", []string{"trusted-key"}).
		SourceAttestation(t.Context(), box.Dir, sha, "refs/heads/main", note)
	if err == nil {
		t.Fatal("attest failed, but SourceAttestation did not")
	}

	if n := strings.Count(err.Error(), "incorrect passphrase"); n != 1 {
		t.Errorf("the error carries attest's output %d times, want once, in the command's error:\n%v", n, err)
	}
	_, title, body := ports.PublishSummary(nil, err)
	if strings.Contains(title+body, "incorrect passphrase") {
		t.Errorf("the publish check carries attest's output:\n%s", body)
	}
	if !strings.Contains(body, "exit 1") {
		t.Errorf("the publish check lost how attest failed:\n%s", body)
	}
}
