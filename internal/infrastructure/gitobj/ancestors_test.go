package gitobj

import (
	"slices"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
)

// Ancestors is head and its whole history, each commit with its parents
// read from its own verified bytes (#269): the merge base kiln pins warden
// to is computed from it.
func TestAncestorsAreTheVerifiedHistory(t *testing.T) {
	repo := gittest.New(t)
	first := repo.Commit("first", "a.txt", "a\n")
	repo.Git("checkout", "-q", "-b", "side")
	side := repo.Commit("side", "s.txt", "s\n")
	repo.Git("checkout", "-q", "main")
	second := repo.Commit("second", "b.txt", "b\n")
	repo.Git("merge", "-q", "--no-ff", "-m", "merge side", "side")
	merge := repo.Head()

	got, err := store(repo).Ancestors(t.Context(), merge, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("Ancestors = %v, want 4 commits", got)
	}
	if !slices.Equal(got[merge], []string{second, side}) || !slices.Equal(got[side], []string{first}) || len(got[first]) != 0 {
		t.Errorf("parents wrong: %v", got)
	}
	if _, err := store(repo).Ancestors(t.Context(), merge, 3); err == nil {
		t.Error("a history over the limit: no error")
	}
}

// A substituted commit in the history is an error, never another history.
func TestAncestorsRefuseASubstitutedCommit(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "a.txt", "a\n")
	second := repo.Commit("second", "b.txt", "b\n")
	third := repo.Commit("third", "c.txt", "c\n")
	orphan := repo.Git("commit-tree", repo.Git("rev-parse", second+"^{tree}"), "-m", "no parents")
	repo.Substitute(second, orphan)
	if _, err := store(repo).Ancestors(t.Context(), third, 10); err == nil {
		t.Error("a substituted commit in the history: no error")
	}
}
