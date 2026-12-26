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

// The file is box state a run without secrets can write on macOS (one
// user for both kinds of run): status prints only entries that are a tag
// ref and a full commit id, so it never prints terminal control characters
// or a command for something other than a tag.
func TestStatusPrintsOnlyWellFormedWaitingTags(t *testing.T) {
	repoWith(t, "")
	sha := strings.Repeat("ab", 20)
	state := `{"tags":[` +
		`{"name":"refs/tags/v1.0.0\u001b]8;;x\u0007","sha":"` + sha + `"},` +
		`{"name":"refs/heads/main","sha":"` + sha + `"},` +
		`{"name":"refs/tags/v2.0.0","sha":"` + sha + `; rm -rf ~"},` +
		`{"name":"refs/tags/v3.0.0 --replace-unproven x","sha":"` + sha + `"},` +
		`{"name":"refs/tags/x/../../heads/main","sha":"` + sha + `"},` +
		`{"name":"refs/tags/v4.0.0","sha":"` + sha + `"}]}`
	if err := os.MkdirAll(".kiln", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(".kiln", "waiting-tags.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, _ := capture(t, "status")
	if got := strings.Count(out, "is not built"); got != 1 || !strings.Contains(out, "v4.0.0 is not built") {
		t.Errorf("status printed %d waiting tags, want only v4.0.0:\n%q", got, out)
	}
	for _, bad := range []string{"\x1b", "\a", "refs/heads/main", "rm -rf", "--replace-unproven", "heads/main"} {
		if strings.Contains(out, bad) {
			t.Errorf("status printed %q:\n%q", bad, out)
		}
	}
}
