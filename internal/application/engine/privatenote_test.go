package engine

import (
	"context"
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
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// A same-repository pull request is confined (no secrets) and still has its
// gate's note confirmed (Skip). Its gate writes the note where it runs and
// cannot push it, as on a box: kiln publishes it once it verifies. With the
// real prover, on Linux that is the run's private repository (#345), and
// the note must still reach the remote, through the same verification.
func TestASameRepositoryPullRequestsNoteReachesTheRemoteFromWhereverItsGateRan(t *testing.T) {
	repos := newNoteRepos(t)
	h := withRealNotes(t, repos)
	h.engine.Adopter = provenance.NewNotes(execx.NewSystem())
	bin := filepath.Join(t.TempDir(), "warden")
	gate := "#!/bin/sh\n" +
		`[ "$1" = run ] && git -c user.name=warden -c user.email=warden@test.local notes --ref=warden add -f -m "signed: this run's note" HEAD >/dev/null 2>&1` + "\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(gate), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	h.engine.Prover = prove.NewWarden(execx.NewSystem(), bin, "")

	r, err := h.engine.Execute(t.Context(), repos.request(t))
	if err != nil {
		t.Fatalf("a passing gate failed: %v", err)
	}
	pushed := repos.remoteNote(t)
	if pushed == "" || r.Note != pushed || r.Phase != run.PhaseSucceeded {
		t.Errorf("remote note = %q, run note = %q, phase = %s: want this run's note published", pushed, r.Note, r.Phase)
	}
}

// What the engine does with a note a gate hands over from its own
// repository: only one that verifies, as the object its bytes are, becomes
// the box's note; anything else fails the publication and leaves the
// clone's notes as they were. A fork's note is never taken in.
func TestOnlyAHandedOverNoteThatVerifiesBecomesTheBoxsNote(t *testing.T) {
	for name, c := range map[string]struct {
		fork      bool
		handed    ports.GateNote
		noAdopter bool
		adopted   bool
		failure   string
	}{
		"a signed note":            {handed: ports.GateNote{Held: true, Blob: []byte("signed: this run's note\n")}, adopted: true},
		"an unsigned note":         {handed: ports.GateNote{Held: true, Blob: []byte("this run's note\n")}, failure: "does not verify"},
		"a note that was not read": {handed: ports.GateNote{Err: errors.New("the note the gate wrote is larger than 1048576 bytes")}, failure: "larger than"},
		"no adopter":               {handed: ports.GateNote{Held: true, Blob: []byte("signed: this run's note\n")}, noAdopter: true, failure: "cannot be checked"},
		"a fork's signed note":     {fork: true, handed: ports.GateNote{Held: true, Blob: []byte("signed: a fork's note\n")}},
	} {
		t.Run(name, func(t *testing.T) {
			repos := newNoteRepos(t)
			h := withRealNotes(t, repos)
			if !c.noAdopter {
				h.engine.Adopter = provenance.NewNotes(execx.NewSystem())
			}
			h.engine.Prover = ports.ProveFunc(func(_ context.Context, r ports.ProveRequest) error {
				h.proved++
				*r.Note = c.handed
				return ports.ErrGatePassedUnpublished // warden could not push
			})
			request := repos.request(t)
			if c.fork {
				request = req(t, isolation.EventPullRequest, true, "refs/pull/199/head")
				request.SHA, request.Dir = repos.sha, repos.box.Dir
			}

			r, err := h.engine.Execute(t.Context(), request)

			local := ""
			if repos.box.Git("for-each-ref", "refs/notes/warden") != "" {
				local = repos.note(repos.box)
			}
			switch {
			case c.adopted:
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				if local == "" || repos.remoteNote(t) != local || r.Note != local {
					t.Errorf("box note %q, remote %q, run %q: want the handed note on all three", local, repos.remoteNote(t), r.Note)
				}
			case c.failure != "":
				if !errors.Is(err, ports.ErrProvenanceUnpublished) || !strings.Contains(err.Error(), c.failure) {
					t.Errorf("err = %v, want a publication failure saying %q", err, c.failure)
				}
				fallthrough
			default:
				if local != "" {
					t.Errorf("the box took in note %s", local)
				}
				if got := repos.remoteNote(t); got != "" {
					t.Errorf("the remote holds %s", got)
				}
			}
			if c.fork && err != nil {
				t.Errorf("a fork's run failed over a note nobody expected: %v", err)
			}
		})
	}
}
