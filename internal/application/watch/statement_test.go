package watch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// statementNotes is the remote's note for every commit: note, "" for none.
type statementNotes struct {
	note  string
	reads int
}

func (n *statementNotes) Published(context.Context, string, string, string) (bool, error) {
	return n.note != "", nil
}

func (n *statementNotes) LocalNote(context.Context, string, string) (string, error) { return "", nil }

func (n *statementNotes) PushNote(context.Context, string, string, string, string) error {
	return errors.New("statementNotes: nothing is pushed")
}

func (n *statementNotes) RemoteNoteMatches(_ context.Context, _, _, _, note string) (bool, error) {
	return note == n.note, nil
}

func (n *statementNotes) RemoteNote(context.Context, string, string, string) (string, error) {
	n.reads++
	return n.note, nil
}

func (n *statementNotes) WardenPostsStatus(context.Context, string, string) (bool, error) {
	return false, nil
}

// A commit red for its statement (ADR 0022) is built again only once the
// remote's note for it is another object: a tick that finds the same note
// records nothing and runs nothing, and the tick after a new note judges
// it (#402 review).
func TestACommitRedForItsStatementWaitsForANewNote(t *testing.T) {
	f := newFixture(t)
	notes := &statementNotes{note: "note-refused"}
	eng := *f.watcher.Engine
	eng.Notes, eng.Republisher = notes, notes
	f.watcher.Engine = &eng

	head := strings.TrimSpace(f.upstream.Git("rev-parse", "HEAD"))
	refused := run.New(head, "refs/heads/main", "push", false, f.watcher.Repo)
	refused.Fail(errors.New("source proof refused: required-step"))
	refused.Cause, refused.StatementNote = run.CauseStatement, "note-refused"
	refused.StatementBasis = eng.StatementBasis(f.watcher.Pipeline)
	if err := f.store.Save(refused); err != nil {
		t.Fatal(err)
	}

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 0 || len(res.Waiting) != 1 || notes.reads != 1 {
		t.Fatalf("the same note: executed %d, waiting %d, reads %d", len(res.Executed), len(res.Waiting), notes.reads)
	}

	notes.note = "note-resigned"
	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 {
		t.Errorf("a new note was not judged: %+v", res)
	}
}
