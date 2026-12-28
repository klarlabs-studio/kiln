package provenance

import (
	"os"
	"path/filepath"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// looseObject is where git keeps a loose object.
func looseObject(dir, id string) string {
	return filepath.Join(dir, ".git", "objects", id[:2], id[2:])
}

// Review of #240, B1: git does not check an object's hash when it reads it.
// A gate that can write .git/objects overwrites the loose file of the
// unsigned note A, which the ref and the remote hold, with the bytes of a
// trusted, signed note B for the same commit. `cat-file A` and `notes show`
// then answer with B. VerifyNote(A) staged and verified B's bytes, and the
// skip, the republish or the reuse stood on A. The staged note is re-hashed
// by `notes add -C`, and its id must be A.
func TestVerifyNoteRefusesAnotherObjectsBytesUnderItsID(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", `{"signed":true,"text":"an earlier, trusted note"}`, sha)
	signed := box.Git("notes", "--ref=warden", "list", sha)
	box.Git("notes", "--ref=warden", "add", "-f", "-m", `{"signed":false,"text":"what the ref and the remote hold"}`, sha)
	unsigned := box.Git("notes", "--ref=warden", "list", sha)

	body, err := os.ReadFile(looseObject(box.Dir, signed))
	if err != nil {
		t.Fatalf("the signed note is not a loose object: %v", err)
	}
	target := looseObject(box.Dir, unsigned)
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, body, 0o600); err != nil {
		t.Fatal(err)
	}
	// The plant took: the box reads B's bytes under A's id.
	if got := box.Git("cat-file", "-p", unsigned); got != `{"signed":true,"text":"an earlier, trusted note"}` {
		t.Fatalf("setup: %s reads %q", unsigned, got)
	}

	runner := &wardenReadingNotes{system: execx.NewSystem()}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	if v := w.VerifyNote(t.Context(), box.Dir, sha, unsigned, trusting); v.Skip() {
		t.Errorf("another object's bytes verified as %s: %+v", unsigned, v)
	}
	if v := w.VerifyNote(t.Context(), box.Dir, sha, signed, trusting); !v.Skip() {
		t.Errorf("the genuine signed note no longer verifies: %+v", v)
	}
}

// A note is named by its full object id, never by a prefix or a revision
// expression git would resolve for it.
func TestVerifyNoteTakesOnlyAFullObjectID(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", `{"signed":true,"text":"a note"}`, sha)
	note := box.Git("notes", "--ref=warden", "list", sha)
	runner := &wardenReadingNotes{system: execx.NewSystem()}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	for _, name := range []string{note[:12], "refs/notes/warden:" + sha, note + "^{}", "-" + note[1:]} {
		if v := w.VerifyNote(t.Context(), box.Dir, sha, name, trusting); v.Skip() {
			t.Errorf("%q verified: %+v", name, v)
		}
	}
	if len(runner.seen) != 0 {
		t.Errorf("warden was asked for a note that is not a full object id: %q", runner.seen)
	}
}
