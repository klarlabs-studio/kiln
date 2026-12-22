package cli

import (
	"strings"
	"testing"
)

// Doctor counts the retired keys next to the trusted ones (#323 review),
// and warns when they can do nothing: without a trusted key, or without a
// proof key that takes them (tree or equivalent).
func TestDoctorReportsTheRetiredKeys(t *testing.T) {
	retired := "SHA256:old@" + strings.Repeat("c3", 20) + ",SHA256:older@" + strings.Repeat("d4", 20)
	for name, c := range map[string]struct {
		trusted, proofKey string
		want              []string
	}{
		"in use": {"KEY1", "tree", []string{"1 trusted signing key(s) and 2 retired key(s) pinned"}},
		"no trusted key": {"", "tree", []string{
			"KILN_RETIRED_KEYS is set without KILN_TRUSTED_KEYS: retired keys are used only next to a trusted one, so nothing they signed is lent"}},
		"no proof key that takes them": {"KEY1", "", []string{
			"KILN_RETIRED_KEYS is set, but KILN_PROOF_KEY names neither tree nor equivalent: the retired keys do nothing"}},
	} {
		t.Run(name, func(t *testing.T) {
			repoWith(t, publishingPipeline)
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
