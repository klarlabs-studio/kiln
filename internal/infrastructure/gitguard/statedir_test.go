package gitguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The guard itself refuses a relative state directory, whoever built it: its
// records would land under the working directory, a clone an untrusted run
// can write among them, and a trusted run would compare against those
// (#266). It fails closed: no watch, no trusted start.
func TestARelativeStateDirIsRefused(t *testing.T) {
	repo, _, _ := box(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	g := &Guard{StateDir: "records"}

	if _, err := g.Watch(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("Watch with a relative state directory = %v, want a refusal", err)
	}
	if err := g.Clean(t.Context(), repo); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("Clean with a relative state directory = %v, want a refusal", err)
	}
	if _, err := os.Stat(filepath.Join(cwd, "records")); !os.IsNotExist(err) {
		t.Errorf("a record was written under the working directory (%v)", err)
	}
}
