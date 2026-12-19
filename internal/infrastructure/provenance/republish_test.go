package provenance

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// #188: the box holds the signed note of a passing gate whose push failed.
// Publishing it is a push of refs/notes/warden, then a read of the remote's.

func TestARepublishedNoteIsTheOneOnTheRemote(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "gate passed", sha)
	n := NewNotes(execx.NewSystem())
	note, err := n.LocalNote(t.Context(), box.Dir, sha)
	if err != nil || note == "" {
		t.Fatalf("LocalNote = %q, %v", note, err)
	}

	if same, err := n.RemoteNoteMatches(t.Context(), box.Dir, "origin", sha, note); err != nil || same {
		t.Fatalf("before the push: %v, %v", same, err)
	}
	if err := n.PushNote(t.Context(), box.Dir, "origin", sha, note); err != nil {
		t.Fatalf("PushNote: %v", err)
	}
	if same, err := n.RemoteNoteMatches(t.Context(), box.Dir, "origin", sha, note); err != nil || !same {
		t.Errorf("after the push: %v, %v", same, err)
	}
	// Pushing again — the attempt after a crash — changes nothing and is fine.
	if err := n.PushNote(t.Context(), box.Dir, "origin", sha, note); err != nil {
		t.Errorf("second PushNote: %v", err)
	}
}

// Another note for the same commit on the remote — a developer's, say — is a
// conflict. Kiln neither forces over it nor calls it a match.
func TestARemoteWithAnotherNoteIsNeitherOverwrittenNorAMatch(t *testing.T) {
	upstream, box, sha := noteFixture(t)
	upstream.Git("notes", "--ref=warden", "add", "-m", "someone else's note", sha)
	box.Git("notes", "--ref=warden", "add", "-m", "gate passed", sha)
	n := NewNotes(execx.NewSystem())
	note, _ := n.LocalNote(t.Context(), box.Dir, sha)

	if err := n.PushNote(t.Context(), box.Dir, "origin", sha, note); err == nil {
		t.Error("a push over another note succeeded")
	}
	if got := upstream.Git("notes", "--ref=warden", "show", sha); got != "someone else's note" {
		t.Errorf("remote note = %q, it was overwritten", got)
	}
	if same, err := n.RemoteNoteMatches(t.Context(), box.Dir, "origin", sha, note); err != nil || same {
		t.Errorf("RemoteNoteMatches = %v, %v", same, err)
	}
}

// Review of #202: the note pushed is the one the failed run recorded. A note
// rewritten on the box since — another gate's — is refused, and nothing is
// pushed.
func TestAPushOfANoteTheBoxNoLongerHoldsIsRefused(t *testing.T) {
	upstream, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", "the failed run's gate", sha)
	n := NewNotes(execx.NewSystem())
	recorded, _ := n.LocalNote(t.Context(), box.Dir, sha)
	box.Git("notes", "--ref=warden", "add", "-f", "-m", "an older gate's note", sha)

	if err := n.PushNote(t.Context(), box.Dir, "origin", sha, recorded); err == nil {
		t.Error("pushed a note other than the recorded one")
	}
	if out := upstream.Git("for-each-ref", "refs/notes/"); out != "" {
		t.Errorf("remote notes = %s", out)
	}
}

// A note on the remote matches nothing when the box holds none for the commit.
func TestNoLocalNoteMatchesNothing(t *testing.T) {
	upstream, box, sha := noteFixture(t)
	upstream.Git("notes", "--ref=warden", "add", "-m", "gate passed", sha)
	if same, err := NewNotes(execx.NewSystem()).RemoteNoteMatches(t.Context(), box.Dir, "origin", sha, ""); err != nil || same {
		t.Errorf("RemoteNoteMatches = %v, %v", same, err)
	}
}

func TestWardenPostsStatus(t *testing.T) {
	for _, tc := range []struct {
		name, file, body string
		want             bool
	}{
		{"no configuration", "", "", false},
		{"no status block", ".warden.yaml", "hooks:\n  pre-push: [test]\n", false},
		{"status enabled", ".warden.yaml", "status:\n  enabled: true\n", true},
		{"status enabled, .yml", ".warden.yml", "status:\n  enabled: true\n", true},
		{"status disabled", ".warden.yaml", "status:\n  enabled: false\n", false},
		{"extends, status unknown", ".warden.yaml", "extends: ../base.yaml\n", true},
		{"extends, status disabled here", ".warden.yaml", "extends: ../base.yaml\nstatus:\n  enabled: false\n", false},
		{"unreadable", ".warden.yaml", "status: [\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := gittest.New(t)
			if tc.file != "" {
				repo.Write(tc.file, tc.body)
			}
			sha := repo.Commit("first", "app.txt", "one\n")
			// The commit's configuration counts, not the working tree's.
			repo.Write(".warden.yaml", "status:\n  enabled: true\n")

			got, err := NewNotes(execx.NewSystem()).WardenPostsStatus(t.Context(), repo.Dir, sha)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("WardenPostsStatus = %v, want %v", got, tc.want)
			}
		})
	}
}

// #241: a .warden.yaml blob substituted in the clone must not decide
// whether warden posts its status: the read refuses, which sends the commit
// to the gate.
func TestWardenPostsStatusRefusesASubstitutedConfig(t *testing.T) {
	repo := gittest.New(t)
	repo.Write(".warden.yaml", "status:\n  enabled: true\n")
	sha := repo.Commit("first", "app.txt", "one\n")
	repo.Write("evil.yaml", "status:\n  enabled: false\n")
	planted := repo.Git("hash-object", "-w", "evil.yaml")
	repo.Substitute(repo.Git("rev-parse", sha+":.warden.yaml"), planted)
	if got := repo.Git("show", sha+":.warden.yaml"); !strings.Contains(got, "false") {
		t.Fatalf("the plant did not take: %q", got)
	}

	got, err := NewNotes(execx.NewSystem()).WardenPostsStatus(t.Context(), repo.Dir, sha)
	if err == nil && !got {
		t.Error("a substituted .warden.yaml said warden posts no status; want a refusal, which gates")
	}
}

// The notes ref is shared by every commit: by the time a box republishes,
// other boxes and developers have pushed notes for other commits. The box's
// ref is behind theirs, and a plain push would be refused for it. Only this
// commit's note is added on top of the remote's, and theirs stay.
func TestARepublishKeepsTheNotesOthersPublishedMeanwhile(t *testing.T) {
	upstream, box, first := noteFixture(t)
	second := upstream.Commit("second", "app.txt", "two\n")
	upstream.Git("notes", "--ref=warden", "add", "-m", "their note", second)
	box.Git("notes", "--ref=warden", "add", "-m", "gate passed", first)
	n := NewNotes(execx.NewSystem())
	note, _ := n.LocalNote(t.Context(), box.Dir, first)

	if err := n.PushNote(t.Context(), box.Dir, "origin", first, note); err != nil {
		t.Fatalf("PushNote: %v", err)
	}
	if got := upstream.Git("notes", "--ref=warden", "show", second); got != "their note" {
		t.Errorf("their note = %q", got)
	}
	if got := upstream.Git("notes", "--ref=warden", "show", first); got != "gate passed" {
		t.Errorf("this box's note = %q", got)
	}
	if same, err := n.RemoteNoteMatches(t.Context(), box.Dir, "origin", first, note); err != nil || !same {
		t.Errorf("RemoteNoteMatches = %v, %v", same, err)
	}
	// The box's own ref, warden's namespace, is not rewritten.
	if out := box.Git("notes", "--ref=warden", "list"); strings.Count(out, "\n") != 0 {
		t.Errorf("box notes = %q", out)
	}
}

// #206: no note for the commit is an answer, "", not an error: the gate run
// compares the box's note before and after, and must tell "none" from "could
// not read".
func TestNoLocalNoteIsEmptyNotAnError(t *testing.T) {
	_, box, sha := noteFixture(t)
	note, err := NewNotes(execx.NewSystem()).LocalNote(t.Context(), box.Dir, sha)
	if err != nil || note != "" {
		t.Errorf("LocalNote = %q, %v", note, err)
	}
}

// A full commit id the box does not hold has no note: "", as git says. Only
// a name git cannot parse is an error.
func TestALocalNoteForAnUnknownCommit(t *testing.T) {
	_, box, _ := noteFixture(t)
	n := NewNotes(execx.NewSystem())
	if note, err := n.LocalNote(t.Context(), box.Dir, strings.Repeat("0123456789", 4)); err != nil || note != "" {
		t.Errorf("unknown full commit id: LocalNote = %q, %v", note, err)
	}
	if _, err := n.LocalNote(t.Context(), box.Dir, "deadbeef"); err == nil {
		t.Error("a name git cannot resolve read as having no note")
	}
}
