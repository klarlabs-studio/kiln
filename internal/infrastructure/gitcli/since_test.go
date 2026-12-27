package gitcli

import (
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// #400: what a commit changed since an earlier one on its history, renames
// as the old and the new path, and an error for anything git can't tell.
func TestSinceListsWhatChangedAndRefusesWhatItCannotTell(t *testing.T) {
	repo := gittest.New(t)
	base := repo.Commit("first", "db/schema.sql", "a\n")
	repo.Commit("docs", "docs/readme.md", "x\n")
	repo.Git("mv", "db/schema.sql", "db/v2.sql")
	repo.Git("commit", "-q", "-m", "rename")
	head := repo.Head()
	g := New(execx.NewSystem())

	got, err := g.Since(t.Context(), repo.Dir, base, head)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := []string{"db/schema.sql", "db/v2.sql", "docs/readme.md"}
	if !slices.Equal(got, want) {
		t.Errorf("Since = %q, want %q", got, want)
	}

	if _, err := g.Since(t.Context(), repo.Dir, head, base); err == nil ||
		!strings.Contains(err.Error(), "not an ancestor") {
		t.Errorf("head..base: err = %v, want not an ancestor", err)
	}
	if _, err := g.Since(t.Context(), repo.Dir, strings.Repeat("e", 40), head); err == nil {
		t.Error("a base git doesn't hold: no error")
	}

	shallow := gittest.New(t)
	shallow.Git("clone", "-q", "--depth", "1", "file://"+repo.Dir, "s")
	if _, err := g.Since(t.Context(), shallow.Dir+"/s", head, head); err == nil ||
		!strings.Contains(err.Error(), "shallow") {
		t.Errorf("a shallow clone: err = %v, want refused as shallow", err)
	}
}

// A submodule the commit's own .gitmodules says to ignore still counts as
// changed when it moved: the repository can't hide a change from a task.
func TestSinceListsASubmoduleTheRepositorySaysToIgnore(t *testing.T) {
	sub := gittest.New(t)
	sub.Commit("first", "lib.txt", "a\n")
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "x\n")
	repo.Git("-c", "protocol.file.allow=always", "submodule", "add", "-q", "file://"+sub.Dir, "vendor/lib")
	repo.Git("config", "-f", ".gitmodules", "submodule.vendor/lib.ignore", "all")
	repo.Git("add", ".gitmodules")
	repo.Git("commit", "-q", "-m", "submodule, ignored")
	base := repo.Head()

	// git add itself obeys ignore = all and would stage nothing: the moved
	// submodule commit is staged directly, as a pushed commit would carry it.
	moved := sub.Commit("second", "lib.txt", "b\n")
	repo.Git("update-index", "--cacheinfo", "160000,"+moved+",vendor/lib")
	repo.Git("commit", "-q", "-m", "move the submodule")

	got, err := New(execx.NewSystem()).Since(t.Context(), repo.Dir, base, repo.Head())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, "vendor/lib") {
		t.Errorf("Since = %q, want the moved submodule vendor/lib", got)
	}
}
