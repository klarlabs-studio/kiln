package cli

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

const statementPipeline = `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
prove:
  from: statement
  require: [test]
`

// A box whose plan builds from statements (ADR 0022) needs a pinned key a
// statement can be signed by and a minimum of steps; doctor says which it
// lacks, and what the box requires.
func TestDoctorJudgesABoxThatBuildsFromStatements(t *testing.T) {
	// A well-formed ed25519 public key, built rather than written out: 32
	// bytes, base64, as KILN_TRUSTED_KEYS takes it.
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	for name, c := range map[string]struct {
		trusted, require string
		want             []string
	}{
		"ready": {key, "lint", []string{
			"ok    builds from delivered statements, no gate on this box: each must show lint, test executed",
			"naming git.example/project",
		}},
		"no minimum": {key, "", []string{
			"FAIL  the plan builds from statements, but KILN_STATEMENT_REQUIRE is empty: the box builds nothing",
		}},
		"no key": {"", "lint", []string{
			"FAIL  the plan builds from statements, but KILN_TRUSTED_KEYS pins no ed25519 key or fingerprint: the box builds nothing",
		}},
		"no remote named": {key, "lint", []string{
			"FAIL  the plan builds from statements, but the box names no remote URL to pin a statement's repository to",
		}},
		"only an SSH fingerprint": {"SHA256:abc", "lint", []string{
			"warn  KILN_TRUSTED_KEYS entry 1 (SHA256:abc) can't vouch for a statement: statements are signed with ed25519",
			"FAIL  the plan builds from statements, but KILN_TRUSTED_KEYS pins no ed25519 key or fingerprint: the box builds nothing",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			repoWith(t, statementPipeline)
			t.Setenv("KILN_TRUSTED_KEYS", c.trusted)
			t.Setenv("KILN_STATEMENT_REQUIRE", c.require)
			remote := "https://git.example/project.git"
			if name == "no remote named" {
				remote = ""
			}
			t.Setenv("KILN_REMOTE_URL", remote)
			t.Setenv("GITHUB_REPOSITORY", "")
			out, errOut, _ := capture(t, "doctor", "--config-only")
			for _, want := range c.want {
				if !strings.Contains(out, want) {
					t.Errorf("doctor output missing %q:\n%s%s", want, out, errOut)
				}
			}
			// No gate runs on such a box: no advice about its gate.
			if strings.Contains(out, "no .warden.yaml") {
				t.Errorf("doctor advises on a gate the box never runs:\n%s", out)
			}
		})
	}
}

// A plan built by warden's gate gets no statement lines.
func TestDoctorSaysNothingOfStatementsForAGatedPlan(t *testing.T) {
	repoWith(t, publishingPipeline)
	t.Setenv("KILN_STATEMENT_REQUIRE", "")
	out, _, _ := capture(t, "doctor", "--config-only")
	if strings.Contains(out, "statement") {
		t.Errorf("doctor speaks of statements for a gated plan:\n%s", out)
	}
}
