package cli

import (
	"bytes"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/boot"
)

const statementPublishing = `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove, publish]
prove:
  from: statement
  require: [test]
publish:
  - kind: image
    image: ghcr.io/example/app
    tags: [sha, latest]
`

const missingGate = "not found: kiln cannot pass a commit without the gate"

// A plan built from statements runs no gate: warden missing is no failure.
// Publishing still asks warden for the source summary: without it none is
// attached, which is a warning, and a failure when the box names an SSH
// key to sign summaries with (#413 review).
func TestDoctorAsksForWardenOnlyWhereItIsUsed(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	for name, c := range map[string]struct {
		plan, signer string
		want, never  []string
	}{
		"a gated plan": {publishingPipeline, "", []string{"FAIL  ", missingGate}, nil},
		"from statements, nothing published": {statementPipeline, "",
			[]string{"no gate runs on this box"}, []string{missingGate, "no source summary"}},
		"from statements, published": {statementPublishing, "",
			[]string{"warn  ", "no source summary"}, []string{missingGate}},
		"from statements, published, summaries signed by SSH key": {statementPublishing, "ssh",
			[]string{"FAIL  ", "source summar"}, []string{missingGate}},
		"from statements, a dry run with an SSH signer": {statementPublishing, "ssh-dry",
			[]string{"no gate runs on this box"}, []string{missingGate, "every publish fails"}},
	} {
		t.Run(name, func(t *testing.T) {
			repoWith(t, c.plan)
			t.Setenv("KILN_WARDEN", filepath.Join(t.TempDir(), "no-warden"))
			t.Setenv("KILN_TRUSTED_KEYS", key)
			t.Setenv("KILN_STATEMENT_REQUIRE", "lint")
			t.Setenv("KILN_REMOTE_URL", "https://git.example/project.git")
			signer := strings.TrimSuffix(c.signer, "-dry")
			if signer != c.signer {
				t.Setenv("KILN_DRY", "1")
			}
			t.Setenv("KILN_WARDEN_SIGNER", signer)
			if signer == "ssh" {
				t.Setenv("KILN_WARDEN_SSH_KEY", gateKey(t))
			}
			out, _, _ := capture(t, "doctor")
			line := wardenLine(out)
			for _, w := range c.want {
				if !strings.Contains(line, w) {
					t.Errorf("warden's line %q lacks %q:\n%s", line, w, out)
				}
			}
			for _, n := range c.never {
				if strings.Contains(out, n) {
					t.Errorf("doctor says %q:\n%s", n, out)
				}
			}
		})
	}
}

// wardenLine is doctor's line about the warden program.
func wardenLine(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "no-warden not found:") {
			return l
		}
	}
	return ""
}

// The MCP doctor agrees: a statement plan that publishes nothing has no
// problem without warden.
func TestTheMCPDoctorAsksForWardenOnlyWhereItIsUsed(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	for name, c := range map[string]struct {
		plan    string
		problem bool
	}{
		"a gated plan":                       {publishingPipeline, true},
		"from statements, nothing published": {statementPipeline, false},
	} {
		t.Run(name, func(t *testing.T) {
			repo := repoWith(t, c.plan)
			t.Setenv("KILN_WARDEN", filepath.Join(t.TempDir(), "no-warden"))
			t.Setenv("KILN_TRUSTED_KEYS", key)
			t.Setenv("KILN_STATEMENT_REQUIRE", "lint")
			deps, err := boot.Build(t.Context(), boot.Options{Dir: repo.Dir})
			if err != nil {
				t.Fatal(err)
			}
			out, err := (&facade{deps: deps}).Doctor(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			has := false
			for _, p := range out.Problems {
				has = has || strings.Contains(p, "no-warden")
			}
			if has != c.problem {
				t.Errorf("a problem about warden: %v, want %v: %v", has, c.problem, out.Problems)
			}
		})
	}
}
