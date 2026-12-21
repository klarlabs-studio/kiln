package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// printedErr is a failed command whose output carries a token, shaped as
// execx.ExitError is.
type printedErr struct{}

func (printedErr) Error() string {
	return "git ls-remote origin: exit 128: Authorization: Bearer SECRETTOKEN"
}
func (printedErr) Summary() string { return "git ls-remote origin: exit 128" }

// A skip kiln could not confirm gives a reason, and the reason is the prove
// check's summary once the gate passes (#307): it names the command that
// failed, never what the command printed.
func TestAnUnconfirmedSkipsReasonCarriesNoCommandOutput(t *testing.T) {
	const sha = "abc1234def5678abc1234def5678abc1234def56"
	skip := ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	policy := isolation.For(isolation.EventPush, false)
	for name, setup := range map[string]func() (*Engine, priorNote){
		"the box's note could not be read": func() (*Engine, priorNote) {
			return &Engine{}, priorNote{err: fmt.Errorf("read the box's note: %w", printedErr{})}
		},
		"the remote could not be asked": func() (*Engine, priorNote) {
			notes := &notesBySHA{
				local:        map[string]string{sha: "note-1"},
				publishedErr: fmt.Errorf("ls-remote: %w", printedErr{}),
			}
			e := &Engine{
				Notes: notes, Republisher: notes,
				NoteVerifier: noteVerifierFunc(func(string) ports.ProvenanceResult { return skip }),
			}
			return e, priorNote{id: "note-1"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, prior := setup()
			got, ok := e.confirmSkip(t.Context(), Request{SHA: sha}, policy, skip, prior, ports.DiscardLogger())
			if ok {
				t.Fatalf("the skip stood: %+v", got)
			}
			if strings.Contains(got.Reason, "SECRETTOKEN") {
				t.Errorf("the reason carries the command's output: %s", got.Reason)
			}
			if !strings.Contains(got.Reason, printedErr{}.Summary()) {
				t.Errorf("the reason lost which command failed: %s", got.Reason)
			}
		})
	}
}

// unreadableRemote is a remote whose note could not be read, the command
// printing a token as it failed.
type unreadableRemote struct{ *notesBySHA }

func (unreadableRemote) RemoteNote(context.Context, string, string, string) (string, error) {
	return "", fmt.Errorf("read the remote's note: %w", printedErr{})
}

// A remote note that could not be read ends unpublished, and that error is
// the prove check's summary (#307): it names the command, not its output.
func TestAnUnreadableRemoteNoteKeepsItsOutputOutOfTheCheck(t *testing.T) {
	notes := unreadableRemote{&notesBySHA{}}
	e := &Engine{
		Republisher:  notes,
		NoteVerifier: noteVerifierFunc(func(string) ports.ProvenanceResult { return ports.ProvenanceResult{} }),
	}

	_, err := e.acceptRemoteNote(t.Context(), Request{SHA: "abc1234def5678"}, isolation.For(isolation.EventPush, false), ports.DiscardLogger())
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err = %v, want ErrProvenanceUnpublished", err)
	}

	_, title, body := ports.ProveSummary(false, "", err)
	if strings.Contains(title+body, "SECRETTOKEN") {
		t.Errorf("the check carries the command's output:\n%s", body)
	}
	if !strings.Contains(body, printedErr{}.Summary()) {
		t.Errorf("the check lost which command failed:\n%s", body)
	}
}
