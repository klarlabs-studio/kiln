package cli

import (
	"strings"
	"testing"
)

// #238 review: an LFS repository whose box does not allow git-lfs builds
// from pointer files; doctor says so.
func TestDoctorWarnsAboutLFSWithoutKilnGitFilters(t *testing.T) {
	repo := repoWith(t, "")
	t.Setenv("KILN_GIT_FILTERS", "")
	out, _, _ := capture(t, "doctor")
	if strings.Contains(out, "Git LFS") {
		t.Errorf("warned about LFS for a repository with none:\n%s", out)
	}
	repo.Write(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	repo.Git("add", "-A")
	repo.Git("commit", "-q", "-m", "lfs")
	out, _, _ = capture(t, "doctor")
	if !strings.Contains(out, "stores files in Git LFS") || !strings.Contains(out, "KILN_GIT_FILTERS=lfs") {
		t.Errorf("no LFS warning:\n%s", out)
	}
}
