package provenance

import (
	"os"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/runnerid"
)

// TestRetiredKeysWithARealWarden pins what kiln relies on in a real warden
// with --retired-key (v0.49.0, warden#502): its verify help offers the flag
// for both proof keys in the form kiln's check reads, and a verify carrying
// it, as kiln builds it, is not refused as a usage error. That a retired
// key's proof is then lent within its bound is warden's to test (#502).
//
// Opt-in: KILN_TEST_WARDEN names a warden v0.49.0 or later. Unset, it skips.
func TestRetiredKeysWithARealWarden(t *testing.T) {
	bin := os.Getenv("KILN_TEST_WARDEN")
	if bin == "" {
		t.Skip("KILN_TEST_WARDEN is not set")
	}
	t.Setenv("WARDEN_CONFIG_DIR", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	sys := execx.NewSystem()

	repo := gittest.New(t)
	repo.Write(".warden.yaml", treeGate)
	head := repo.Commit("base", "README.md", "base\n")

	tree := NewTree(sys, bin, []string{"SHA256:trusted"}, runnerid.Identity{}, nil)
	help := tree.usage(t.Context())
	for _, key := range []string{"tree", "equivalent"} {
		if !serves(help, "retired-key", key) {
			t.Fatalf("kiln does not read %s's help as offering --retired-key for the %s key:\n%s", bin, key, help)
		}
	}

	retired := "SHA256:retired@" + head
	tree.RetiredKeys = []string{retired}
	tree.basis = (&fixedBasis{b: Basis{Anchor: head}}).of
	tree.Warn = func(msg string) { t.Errorf("warned with a warden that takes the flag: %s", msg) }
	got := tree.Verify(t.Context(), repo.Dir, head, "kiln-runner-v1:sha256:x", nil, "", "origin", "main", "")
	for _, refusal := range []string{"flag provided but not defined", "retired-key", "usage"} {
		if strings.Contains(got.Reason, refusal) {
			t.Errorf("warden refused the verify kiln built (%q): %s", refusal, got.Reason)
		}
	}
}
