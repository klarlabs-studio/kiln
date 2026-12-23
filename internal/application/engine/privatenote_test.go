package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/prove"
)

// wardenEmail is the identity the fake warden writes its note with, built
// from parts so no address appears in the source.
var wardenEmail = strings.Join([]string{"warden", "test.local"}, "@")

// sameRepositoryGate is the real prover with a warden that passes and
// writes a note where it runs, signed or not: what a box's warden does with
// a same-repository pull request. ownRepository decides where it runs.
func sameRepositoryGate(t *testing.T, note string, ownRepository bool) *prove.Warden {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "warden")
	gate := "#!/bin/sh\n"
	if note != "" {
		gate += `[ "$1" = run ] && git -c user.name=warden -c user.email=` + wardenEmail + ` notes --ref=warden add -f -m "` +
			note + `" HEAD >/dev/null 2>&1` + "\n"
	}
	gate += "exit 0\n"
	if err := os.WriteFile(bin, []byte(gate), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	w := prove.NewWarden(execx.NewSystem(), bin, "")
	w.OwnRepositories = func(p isolation.Policy) bool { return ownRepository && p.Confined() }
	return w
}

// notesOf is every notes ref repo holds, with what it points at.
func notesOf(n noteRepos, which string) string {
	if which == "box" {
		return n.box.Git("for-each-ref", "refs/notes/")
	}
	return n.upstream.Git("for-each-ref", "refs/notes/")
}

// #350: a same-repository pull request whose gate ran in a repository of
// its own (Linux) is decided by the gate's verdict alone. That gate could
// not read the box's key, so its note is signed by no key the box trusts:
// none is expected, nothing leaves that repository, and the notes of the
// box and of the remote are as they were.
func TestASameRepositoryPullRequestInARepositoryOfItsOwnPassesOnTheVerdict(t *testing.T) {
	repos := newNoteRepos(t)
	h := withRealNotes(t, repos)
	h.engine.Prover = sameRepositoryGate(t, "signed: the gate's note", true)
	boxBefore, remoteBefore := notesOf(repos, "box"), notesOf(repos, "remote")

	r, err := h.engine.Execute(t.Context(), repos.request(t))

	if err != nil || r.Phase != run.PhaseSucceeded {
		t.Fatalf("a passing gate: phase %s, err %v; want it to pass on its verdict", r.Phase, err)
	}
	if r.Note != "" {
		t.Errorf("the run names note %s", r.Note)
	}
	if got := notesOf(repos, "box"); got != boxBefore {
		t.Errorf("the box's notes changed:\n%s\nwere:\n%s", got, boxBefore)
	}
	if got := notesOf(repos, "remote"); got != remoteBefore {
		t.Errorf("the remote's notes changed:\n%s\nwere:\n%s", got, remoteBefore)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionSuccess {
		t.Errorf("kiln's check = %s, want success", c)
	}
}

// The same pull request with its gate in a worktree of the clone (macOS):
// its note is expected, published once it verifies, and its absence fails
// the run. Nothing changes there. Unconfined, as on macOS, where nothing
// is: on Linux a confined gate cannot write the clone's notes at all.
func TestASameRepositoryPullRequestInTheClonesWorktreeStillExpectsItsNote(t *testing.T) {
	for name, c := range map[string]struct {
		note      string
		published bool
	}{
		"a signed note": {note: "signed: the gate's note", published: true},
		"no note":       {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KILN_CONFINE", "off")
			repos := newNoteRepos(t)
			h := withRealNotes(t, repos)
			h.engine.Prover = sameRepositoryGate(t, c.note, false)

			r, err := h.engine.Execute(t.Context(), repos.request(t))

			if !c.published {
				if !errors.Is(err, ports.ErrProvenanceUnpublished) {
					t.Errorf("a gate that wrote no note: err %v, want the publication to fail", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if pushed := repos.remoteNote(t); pushed == "" || r.Note != pushed {
				t.Errorf("remote note %q, run note %q: want the gate's note published", pushed, r.Note)
			}
		})
	}
}
