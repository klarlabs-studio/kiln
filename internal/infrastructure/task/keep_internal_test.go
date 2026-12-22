//go:build unix

package task

import (
	"os"
	"path/filepath"
	"testing"
)

// matchWithin resolves links before copyOut opens the file, so a link that
// appears in between (the build is still able to write the tree) must not be
// followed: the open itself refuses it.
func TestCopyOutDoesNotFollowALinkThatAppearedAfterTheMatch(t *testing.T) {
	tree, dest, outside := t.TempDir(), t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "id_ed25519")
	if err := os.WriteFile(secret, []byte("not for the keep directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(tree, "coverage.out")); err != nil {
		t.Fatal(err)
	}

	if _, err := copyOut(filepath.Join(tree, "coverage.out"), filepath.Join(dest, "coverage.out")); err == nil {
		t.Error("copyOut followed a link swapped in for a matched file")
	}
	if body, err := os.ReadFile(filepath.Join(dest, "coverage.out")); err == nil && len(body) > 0 {
		t.Errorf("the link's target reached the keep directory: %q", body)
	}
}
