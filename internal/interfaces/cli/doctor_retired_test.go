package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// commitKeyWarden is a warden whose verify takes --retired-key for the
// commit key too (warden#510), or, with takes false, only for tree and
// equivalent (v0.49.0).
func commitKeyWarden(t *testing.T, takes bool) string {
	t.Helper()
	use := "with --proof-key tree or equivalent: a retired signer, repeatable."
	if takes {
		use += " It applies to the commit key too, a single-commit verify and --range (#503)."
	}
	bin := filepath.Join(t.TempDir(), "warden")
	script := "#!/bin/sh\nif [ \"$2\" = \"-h\" ]; then printf '  -key string\\n    \\tpinned keys\\n  -retired-key value\\n    \\t" +
		use + "\\n' >&2; exit 2; fi\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	return bin
}

// Doctor counts the retired keys next to the trusted ones (#323 review),
// says where they are used, and warns when they can do nothing: without a
// trusted key, or with neither a proof key that takes them (tree or
// equivalent) nor a warden that takes them for the commit key (#330).
func TestDoctorReportsTheRetiredKeys(t *testing.T) {
	retired := "SHA256:old@" + strings.Repeat("c3", 20) + ",SHA256:older@" + strings.Repeat("d4", 20)
	for name, c := range map[string]struct {
		trusted, proofKey string
		commitKey         bool
		want              []string
	}{
		"tree, and the commit key": {"KEY1", "tree", true, []string{
			"1 trusted signing key(s) and 2 retired key(s) pinned: a retired key's note or proof is trusted up to its " +
				"last_signed for the tree and equivalent keys and the commit key's skip and source summary"}},
		"tree only": {"KEY1", "tree", false, []string{
			"1 trusted signing key(s) and 2 retired key(s) pinned: a retired key's note or proof is trusted up to its " +
				"last_signed for the tree and equivalent keys",
			"the commit key's skip and the source summary refuse a retired key's notes: this warden's verify does not take them there (warden#510)"}},
		"the commit key only": {"KEY1", "", true, []string{
			"1 trusted signing key(s) and 2 retired key(s) pinned: a retired key's note or proof is trusted up to its " +
				"last_signed for the commit key's skip and source summary"}},
		"no trusted key": {"", "tree", true, []string{
			"KILN_RETIRED_KEYS is set without KILN_TRUSTED_KEYS: retired keys are used only next to a trusted one, so nothing they signed is lent"}},
		"nothing takes them": {"KEY1", "", false, []string{
			"KILN_RETIRED_KEYS is set, but KILN_PROOF_KEY names neither tree nor equivalent, and this warden's verify " +
				"does not take them for the commit key (warden#510): the retired keys do nothing"}},
	} {
		t.Run(name, func(t *testing.T) {
			repoWith(t, publishingPipeline)
			t.Setenv("KILN_WARDEN", commitKeyWarden(t, c.commitKey))
			t.Setenv("KILN_RETIRED_KEYS", retired)
			t.Setenv("KILN_TRUSTED_KEYS", c.trusted)
			t.Setenv("KILN_PROOF_KEY", c.proofKey)
			out, errOut, _ := capture(t, "doctor")
			for _, want := range c.want {
				if !strings.Contains(out, want) {
					t.Errorf("doctor output missing %q:\n%s%s", want, out, errOut)
				}
			}
		})
	}
}
