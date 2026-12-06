package provenance

import (
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// These run real git against real repositories. Whether a note reached a
// remote is a question about git's object model and transport, and a fake
// answering it would only restate what the test assumed.

// noteFixture is an upstream and a box clone, with one commit both have.
func noteFixture(t *testing.T) (upstream, box *gittest.Repo, sha string) {
	t.Helper()
	upstream = gittest.New(t)
	sha = upstream.Commit("first", "app.txt", "one\n")
	box = upstream.Clone(t)
	return upstream, box, sha
}

func TestANoteOnlyTheBoxHoldsIsNotPublished(t *testing.T) {
	_, box, sha := noteFixture(t)
	// What warden leaves behind when its notes push fails: the note exists,
	// locally, and nowhere else (#79).
	box.Git("notes", "--ref=warden", "add", "-m", "gate passed", sha)

	published, err := NewNotes(execx.NewSystem()).Published(t.Context(), box.Dir, "origin", sha)
	if err != nil {
		t.Fatalf("Published: %v", err)
	}
	if published {
		t.Error("a note only the box holds was reported as published")
	}
}

func TestANotePushedToTheRemoteIsPublished(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "gate passed", sha)
	box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")

	published, err := NewNotes(execx.NewSystem()).Published(t.Context(), box.Dir, "origin", sha)
	if err != nil {
		t.Fatalf("Published: %v", err)
	}
	if !published {
		t.Error("a note the remote holds was reported as unpublished")
	}
}

func TestARemoteNoteForAnotherCommitDoesNotCount(t *testing.T) {
	upstream, box, first := noteFixture(t)
	second := upstream.Commit("second", "app.txt", "two\n")
	box.Git("fetch", "-q", "origin")
	box.Git("notes", "--ref=warden", "add", "-m", "gate passed", first)
	box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")
	box.Git("notes", "--ref=warden", "add", "-m", "gate passed", second)

	published, err := NewNotes(execx.NewSystem()).Published(t.Context(), box.Dir, "origin", second)
	if err != nil {
		t.Fatalf("Published: %v", err)
	}
	if published {
		t.Error("the remote holds notes, but not for this commit")
	}
}

func TestARemoteWithNoNotesAtAllIsNotAnError(t *testing.T) {
	_, box, sha := noteFixture(t)

	published, err := NewNotes(execx.NewSystem()).Published(t.Context(), box.Dir, "origin", sha)
	if err != nil {
		t.Fatalf("a remote nobody has published to yet is an answer, not a failure: %v", err)
	}
	if published {
		t.Error("published = true with no notes ref on the remote")
	}
}

func TestAnUnreachableRemoteIsAnErrorNotAnAnswer(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("remote", "set-url", "origin", t.TempDir()+"/gone")

	_, err := NewNotes(execx.NewSystem()).Published(t.Context(), box.Dir, "origin", sha)
	if err == nil {
		t.Fatal("could not reach the remote, and said so with a verdict")
	}
	if !strings.Contains(err.Error(), "origin") {
		t.Errorf("the error must name the remote it could not read: %v", err)
	}
}

func TestTheCheckLeavesNoScratchRefBehind(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "gate passed", sha)
	box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")

	if _, err := NewNotes(execx.NewSystem()).Published(t.Context(), box.Dir, "origin", sha); err != nil {
		t.Fatal(err)
	}
	// warden owns refs/notes/*. A ref kiln left there would show up in its
	// listings and in every `git notes merge` the operator runs by hand.
	if refs := box.Git("for-each-ref", "refs/notes/"); strings.Contains(refs, "kiln") {
		t.Errorf("scratch ref left behind:\n%s", refs)
	}
	if local := box.Git("notes", "--ref=warden", "show", sha); local != "gate passed" {
		t.Errorf("the check changed the box's own note: %q", local)
	}
}

func TestACheckoutWithNoSuchRemoteSaysSo(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("remote", "remove", "origin")

	_, err := NewNotes(execx.NewSystem()).Published(t.Context(), box.Dir, "origin", sha)
	if !errors.Is(err, ports.ErrNoRemote) {
		t.Fatalf("err = %v, want ErrNoRemote: no remote is not the same as an unreachable one", err)
	}
}
