package provenance

import (
	"context"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// wardenReadingNotes runs git for real and stands in for warden verify: it
// reads the note for --commit from refs/notes/warden in the directory warden
// runs in, as warden does, and passes it when it says it is signed. It
// records the notes it saw.
type wardenReadingNotes struct {
	system execx.Runner
	seen   []string
}

func (w *wardenReadingNotes) LookPath(name string) (string, error) { return name, nil }

func (w *wardenReadingNotes) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	if c.Name != "warden" {
		return w.system.Run(ctx, c)
	}
	commit := ""
	for i, a := range c.Args {
		if a == "--commit" && i+1 < len(c.Args) {
			commit = c.Args[i+1]
		}
	}
	shown, err := w.system.Run(ctx, execx.Cmd{Name: "git", Args: []string{"notes", "--ref=warden", "show", commit}, Dir: c.Dir})
	if err != nil {
		return shown, err
	}
	w.seen = append(w.seen, shown.Output())
	if !strings.Contains(shown.Output(), `"signed":true`) {
		return execx.Result{}, &execx.ExitError{Code: 1}
	}
	return execx.Result{}, nil
}

// #210: VerifyNote verifies the note named by its id, not whatever the box's
// refs/notes/warden holds by the time warden reads it, and writes nothing
// the box can see.
func TestVerifyNoteVerifiesThatExactObject(t *testing.T) {
	_, box, sha := noteFixture(t)
	box.Git("notes", "--ref=warden", "add", "-m", `{"signed":true,"text":"the verified note"}`, sha)
	signed := box.Git("notes", "--ref=warden", "list", sha)
	box.Git("notes", "--ref=warden", "add", "-f", "-m", `{"signed":false,"text":"written since"}`, sha)
	unsigned := box.Git("notes", "--ref=warden", "list", sha)
	refsBefore := box.Git("for-each-ref")

	runner := &wardenReadingNotes{system: execx.NewSystem()}
	w := NewWarden(runner, "warden", []string{"trusted-key"})

	if v := w.VerifyNote(t.Context(), box.Dir, sha, signed, trusting); !v.Skip() {
		t.Errorf("the signed note: %+v", v)
	}
	if v := w.VerifyNote(t.Context(), box.Dir, sha, unsigned, trusting); v.Skip() {
		t.Errorf("the unsigned note verified: %+v", v)
	}
	if len(runner.seen) != 2 || runner.seen[0] != `{"signed":true,"text":"the verified note"}` || runner.seen[1] != `{"signed":false,"text":"written since"}` {
		t.Errorf("warden read %q", runner.seen)
	}
	if after := box.Git("for-each-ref"); after != refsBefore {
		t.Errorf("the box's refs changed:\n%s\nwas\n%s", after, refsBefore)
	}
	if got := box.Git("notes", "--ref=warden", "list", sha); got != unsigned {
		t.Errorf("the box's note is now %s", got)
	}
}

// Fail closed: a note the box does not hold, no pinned key, or a fork's run
// verifies nothing, and warden is not asked.
func TestVerifyNoteRefusesWhatItCannotPin(t *testing.T) {
	_, box, sha := noteFixture(t)
	runner := &wardenReadingNotes{system: execx.NewSystem()}

	missing := strings.Repeat("ab", 20)
	if v := NewWarden(runner, "warden", []string{"k"}).VerifyNote(t.Context(), box.Dir, sha, missing, trusting); v.Skip() {
		t.Errorf("a note the box does not hold verified: %+v", v)
	}
	box.Git("notes", "--ref=warden", "add", "-m", `{"signed":true,"text":"a note"}`, sha)
	note := box.Git("notes", "--ref=warden", "list", sha)
	if v := NewWarden(runner, "warden", nil).VerifyNote(t.Context(), box.Dir, sha, note, trusting); v.Skip() {
		t.Errorf("verified with no pinned key: %+v", v)
	}
	if v := NewWarden(runner, "warden", []string{"k"}).VerifyNote(t.Context(), box.Dir, sha, note, forkPR); v.Skip() {
		t.Errorf("verified for a fork: %+v", v)
	}
	if len(runner.seen) != 0 {
		t.Errorf("warden was asked %d times", len(runner.seen))
	}
}

// RemoteNote names the remote's note object and leaves it readable on the
// box, so it can be verified by id.
func TestRemoteNoteIsVerifiableByID(t *testing.T) {
	upstream, box, sha := noteFixture(t)
	n := NewNotes(execx.NewSystem())
	if note, err := n.RemoteNote(t.Context(), box.Dir, "origin", sha); err != nil || note != "" {
		t.Fatalf("no notes: %q, %v", note, err)
	}
	upstream.Git("notes", "--ref=warden", "add", "-m", `{"signed":true,"text":"run A"}`, sha)
	want := upstream.Git("notes", "--ref=warden", "list", sha)

	note, err := n.RemoteNote(t.Context(), box.Dir, "origin", sha)
	if err != nil || note != want {
		t.Fatalf("RemoteNote = %q, %v, want %s", note, err, want)
	}
	runner := &wardenReadingNotes{system: execx.NewSystem()}
	if v := NewWarden(runner, "warden", []string{"k"}).VerifyNote(t.Context(), box.Dir, sha, note, trusting); !v.Skip() {
		t.Errorf("the remote's note: %+v", v)
	}
	if out := box.Git("for-each-ref", "refs/notes/"); out != "" {
		t.Errorf("the box kept notes refs: %s", out)
	}
}
