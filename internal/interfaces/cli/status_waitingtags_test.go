package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #373: kiln status says which tags wait on a box that does not build tags,
// with the command that builds each, as the box's last tick found them.
func TestStatusSaysWhichTagsWait(t *testing.T) {
	repoWith(t, "")
	sha := strings.Repeat("ab", 20)
	state := `{"checked":"2026-12-26T14:00:00Z","tags":[{"name":"refs/tags/v0.38.1","sha":"` + sha + `"}]}`
	if err := os.MkdirAll(".kiln", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(".kiln", "waiting-tags.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, _ := capture(t, "status")
	if !strings.Contains(out, "v0.38.1 is not built") ||
		!strings.Contains(out, "kiln run --event tag --ref refs/tags/v0.38.1 --sha "+sha) {
		t.Errorf("status does not say the tag waits, with its command:\n%s", out)
	}
}

// Nothing waiting, nothing said.
func TestStatusIsQuietWithoutWaitingTags(t *testing.T) {
	repoWith(t, "")
	out, _, _ := capture(t, "status")
	if strings.Contains(out, "is not built") {
		t.Errorf("status talks of waiting tags:\n%s", out)
	}
}
