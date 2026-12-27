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
