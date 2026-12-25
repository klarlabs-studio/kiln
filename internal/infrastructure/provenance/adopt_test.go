package provenance

import (
	"context"
	"os"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// adoptRepos is a remote holding a note for its commit, and a box clone
// that has not fetched any notes.
func adoptRepos(t *testing.T) (remote, box *gittest.Repo, sha string) {
	t.Helper()
	remote = gittest.New(t)
	sha = remote.Commit("first", "app.txt", "one\n")
	remote.Git("notes", "--ref=warden", "add", "-m", "signed: gated before the push", sha)
	return remote, remote.Clone(t), sha
}

func adopter(remote *gittest.Repo) *Notes {
	n := NewNotes(execx.NewSystem())
	n.PinnedURL = remote.Dir
	return n
}

// #384 review (1): adopting the remote's note leaves the box's notes ref on
// the remote's history, as warden's own fetch would: a later plain fetch of
// refs/notes/warden still fast-forwards. A commit of the box's own there
// would be rejected as non-fast-forward from then on, and warden ignores
// that error.
func TestAnAdoptedNoteKeepsTheBoxOnTheRemotesNotesHistory(t *testing.T) {
	remote, box, sha := adoptRepos(t)
	got, err := adopter(remote).AdoptRemoteNote(t.Context(), box.Dir, sha)
	if err != nil || got == "" {
		t.Fatalf("AdoptRemoteNote = %q, %v", got, err)
	}
	if box.Git("rev-parse", "refs/notes/warden") != remote.Git("rev-parse", "refs/notes/warden") {
		t.Error("the box's notes ref is not the remote's notes commit")
	}
	other := remote.Commit("second", "app.txt", "two\n")
	remote.Git("notes", "--ref=warden", "add", "-m", "signed: a later note", other)
	box.Git("fetch", "-q", "origin", "refs/notes/warden:refs/notes/warden")

	// A box whose ref is behind the remote's moves forward the same way.
	third := remote.Commit("third", "app.txt", "three\n")
	remote.Git("notes", "--ref=warden", "add", "-m", "signed: the third", third)
	if _, err := adopter(remote).AdoptRemoteNote(t.Context(), box.Dir, third); err != nil {
		t.Fatal(err)
	}
	if box.Git("rev-parse", "refs/notes/warden") != remote.Git("rev-parse", "refs/notes/warden") {
		t.Error("a box behind the remote was not moved to the remote's notes commit")
	}
}

// Only a box whose notes have really diverged from the remote's gets a
// notes commit of its own, and that needs no identity configured.
func TestADivergedBoxAdoptsWithoutAnIdentity(t *testing.T) {
	remote, box, sha := adoptRepos(t)
	mine := box.Commit("mine", "box.txt", "b\n")
	box.Git("notes", "--ref=warden", "add", "-m", "signed: the box's own", mine)
	box.Git("config", "--unset", "user.name")
	box.Git("config", "--unset", "user.email")
	// No identity anywhere, and none guessed from the host.
	box.Git("config", "user.useConfigOnly", "true")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
		t.Setenv(k, "") // restored after the test
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}

	got, err := adopter(remote).AdoptRemoteNote(t.Context(), box.Dir, sha)
	if err != nil || got != remote.Git("notes", "--ref=warden", "list", sha) {
		t.Fatalf("AdoptRemoteNote = %q, %v; want the remote's note", got, err)
	}
	if box.Git("notes", "--ref=warden", "list", mine) == "" {
		t.Error("the box's own note was lost")
	}
}

// #384 review (2): a symbolic notes ref is refused, named; nothing is
// written through it.
func TestASymbolicNotesRefIsRefused(t *testing.T) {
	remote, box, sha := adoptRepos(t)
	box.Git("symbolic-ref", "refs/notes/warden", "refs/heads/main")
	before := box.Git("rev-parse", "refs/heads/main")

	_, err := adopter(remote).AdoptRemoteNote(t.Context(), box.Dir, sha)
	if err == nil || !strings.Contains(err.Error(), "symbolic") {
		t.Errorf("err = %v, want the symbolic ref refused", err)
	}
	if box.Git("rev-parse", "refs/heads/main") != before {
		t.Error("a branch was written through the symbolic notes ref")
	}
}

// racingRunner runs race just before kiln's update-ref of the notes ref.
type racingRunner struct {
	execx.Runner
	race func()
}

func (r racingRunner) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	if len(c.Args) > 0 && c.Args[0] == "update-ref" && r.race != nil {
		r.race()
	}
	return r.Runner.Run(ctx, c)
}

// The notes ref changed between kiln's read and its write: the write is
// refused (compare-and-swap with the value read), never made over it.
func TestTheNotesRefIsMovedOnlyFromTheValueRead(t *testing.T) {
	remote, box, sha := adoptRepos(t)
	n := adopter(remote)
	raced := false
	n.Runner = racingRunner{Runner: execx.NewSystem(), race: func() {
		if !raced { // before kiln's first update-ref only
			raced = true
			box.Git("notes", "--ref=warden", "add", "-m", "written meanwhile", sha)
		}
	}}
	if _, err := n.AdoptRemoteNote(t.Context(), box.Dir, sha); err == nil {
		t.Error("the notes ref was moved over a change made meanwhile")
	}
	if got := box.Git("cat-file", "-p", box.Git("notes", "--ref=warden", "list", sha)); got != "written meanwhile" {
		t.Errorf("the box's note is %q, want the one written meanwhile", got)
	}
}
