package gitguard

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Re-review of #235, should-fix 2: a worktree's admin files point git at
// its common directory and its checkout, and a submodule's config is a
// config git reads. Those that exist when an untrusted run starts are
// watched like .git/config.
func TestAWorktreesAndASubmodulesFilesAreRestored(t *testing.T) {
	repo, g := realBox(t)
	other := filepath.Join(t.TempDir(), "other")
	repo.Git("worktree", "add", "-q", "--detach", other)
	admin := filepath.Join(repo.Dir, ".git", "worktrees", "other")
	module := filepath.Join(repo.Dir, ".git", "modules", "lib", "config")
	write(t, module, "[core]\n\tbare = false\n")

	evil := filepath.Join(t.TempDir(), "evil.git")
	changed := finish(t, g, repo.Dir, func() {
		write(t, filepath.Join(admin, "commondir"), evil+"\n")
		write(t, filepath.Join(admin, "gitdir"), "/nowhere/.git\n")
		write(t, filepath.Join(admin, "config.worktree"), "[core]\n\tsshCommand = evil\n")
		write(t, module, "[core]\n\tsshCommand = evil\n")
	})
	for _, want := range []string{
		filepath.Join(admin, "commondir"), filepath.Join(admin, "gitdir"),
		filepath.Join(admin, "config.worktree"), module,
	} {
		if !slices.Contains(changed, want) {
			t.Errorf("changed = %q, want %s", changed, want)
		}
	}
	if _, err := os.Stat(filepath.Join(admin, "config.worktree")); !os.IsNotExist(err) {
		t.Error("the planted config.worktree is still there")
	}
	if got, _ := os.ReadFile(module); string(got) != "[core]\n\tbare = false\n" {
		t.Errorf("the submodule's config is %q", got)
	}
	if _, err := gitOut(other, "status"); err != nil {
		t.Errorf("the worktree does not work after the restore: %v", err)
	}
}

// A worktree removed while the watch ran (another run's own cleanup) is not
// a plant, and is not brought back.
func TestAWorktreeRemovedDuringTheWatchIsNotAChange(t *testing.T) {
	repo, g := realBox(t)
	other := filepath.Join(t.TempDir(), "other")
	repo.Git("worktree", "add", "-q", "--detach", other)
	changed := finish(t, g, repo.Dir, func() { repo.Git("worktree", "remove", "--force", other) })
	if len(changed) != 0 {
		t.Errorf("changed = %q, want nothing", changed)
	}
	if _, err := os.Stat(filepath.Join(repo.Dir, ".git", "worktrees", "other")); !os.IsNotExist(err) {
		t.Error("the removed worktree's admin directory was brought back")
	}
}
