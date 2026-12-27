package cli

import (
	"crypto/ed25519"
	"encoding/base64"
	"regexp"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/boot"
)

// statementFingerprint is a key's fingerprint as a statement names it.
var statementFingerprint = regexp.MustCompile(`^[0-9a-f]{16}$`)

// checkStatement judges a box whose plan builds from delivered statements
// (ADR 0022): a key a statement can be signed by, and the box's minimum
// steps. Without either, such a box builds nothing.
func (r *doctorReport) checkStatement(deps *boot.Deps) {
	if !deps.Pipeline.FromStatement() {
		return
	}
	env, from := r.settings(deps)
	usable := 0
	for i, k := range env.TrustedKeys {
		if statementFingerprint.MatchString(k) || isEd25519Key(k) {
			usable++
			continue
		}
		r.warn("KILN_TRUSTED_KEYS entry %d (%s) can't vouch for a statement: statements are signed with ed25519, "+
			"named by the whole key or its 16-hex fingerprint (%s)", i+1, k, from)
	}
	failed := false
	if usable == 0 {
		r.fail("the plan builds from statements, but KILN_TRUSTED_KEYS pins no ed25519 key or fingerprint: the box builds nothing (%s)", from)
		failed = true
	}
	if len(env.StatementRequire) == 0 {
		r.fail("the plan builds from statements, but KILN_STATEMENT_REQUIRE is empty: the box builds nothing (%s); "+
			"it names the steps every statement must show executed", from)
		failed = true
	}
	if failed {
		return
	}
	required := append([]string{}, env.StatementRequire...)
	for _, s := range deps.Pipeline.Prove.Require {
		if !slices.Contains(required, s) {
			required = append(required, s)
		}
	}
	r.ok("builds from delivered statements, no gate on this box: each must show %s executed, "+
		"signed by one of %d pinned key(s)", strings.Join(required, ", "), usable)
}

func isEd25519Key(k string) bool {
	raw, err := base64.StdEncoding.Strict().DecodeString(k)
	return err == nil && len(raw) == ed25519.PublicKeySize
}
