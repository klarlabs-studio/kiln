package engine

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// withAdopter is withRealNotes, with the box's notes adapter reading the
// remote at pinned.
func withAdopter(t *testing.T, repos noteRepos, pinned string) *harness {
	t.Helper()
	h := withRealNotes(t, repos)
	notes := provenance.NewNotes(execx.NewSystem())
	notes.PinnedURL = pinned
	h.engine.Notes, h.engine.Republisher, h.engine.Adopter = notes, notes, notes
	return h
}

// #384: a commit gated elsewhere and pushed with its trusted note. The box
// clone does not hold the note yet when kiln reads it (warden verify fetches
// it later), so the skip was refused and the gate ran again. kiln now brings
// the pinned remote's note in first: the skip stands on that exact object,
// which the box then holds.
func TestAPushedTrustedNoteTheBoxLacksStillSkipsTheGate(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "signed: gated before the push", repos.sha)
	if notesOf(repos, "box") != "" {
		t.Fatal("the box clone already holds notes")
	}
	h := withAdopter(t, repos, repos.upstream.Dir)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}

	r, err := h.engine.Execute(t.Context(), repos.request(t))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if h.proved != 0 || !r.Skipped {
		t.Errorf("proved = %d, skipped = %v: the pushed note did not stand in for the gate", h.proved, r.Skipped)
	}
	if got, want := repos.note(repos.box), repos.note(repos.upstream); got != want {
		t.Errorf("the box holds note %q, want the remote's %q", got, want)
	}
}

// The note is read from the pinned URL, never from the clone's own remote,
// which a run can rewrite.
func TestTheRemotesNoteIsReadFromThePinnedURL(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "signed: gated before the push", repos.sha)
	decoy := repos.upstream.Clone(t)
	repos.box.Git("remote", "set-url", "origin", decoy.Dir)
	h := withAdopter(t, repos, repos.upstream.Dir)

	prior := h.engine.readPriorNote(t.Context(), repos.request(t))
	if prior.err != nil || prior.id != repos.note(repos.upstream) {
		t.Errorf("prior = %+v, want the pinned remote's note %q", prior, repos.note(repos.upstream))
	}
}

// A note the box already holds for the commit is never overwritten by the
// remote's: the remote then holds another, and the gate runs (#199).
func TestABoxNoteIsNeverOverwrittenByTheRemotes(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "signed: the remote's", repos.sha)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: the box's own", repos.sha)
	mine := repos.note(repos.box)
	h := withAdopter(t, repos, repos.upstream.Dir)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}

	r, _ := h.engine.Execute(t.Context(), repos.request(t))
	if h.proved != 1 || r.Skipped {
		t.Errorf("proved = %d, skipped = %v: want the gate, the remote holding another note", h.proved, r.Skipped)
	}
	if repos.note(repos.box) == repos.note(repos.upstream) || repos.box.Git("cat-file", "-p", mine) != "signed: the box's own" {
		t.Error("the box's own note was overwritten by the remote's")
	}
}

// A remote whose note cannot be read leaves the decision a re-prove, saying
// why; the gate's own note binds as before.
func TestARemoteNoteThatCannotBeFetchedIsAReprove(t *testing.T) {
	repos := newNoteRepos(t)
	h := withAdopter(t, repos, repos.upstream.Dir+"-gone")
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}

	req := repos.request(t)
	prior := h.engine.readPriorNote(t.Context(), req)
	v, ok := h.engine.confirmSkip(t.Context(), req, isolation.Policy{}, h.verdict, prior, obs.Discard())
	if ok || v.Decision != ports.DecisionReprove || !strings.Contains(v.Reason, "could not bring") {
		t.Errorf("decision %s (%q), confirmed %v: want a re-prove naming the failed fetch", v.Decision, v.Reason, ok)
	}
	r, _ := h.engine.Execute(t.Context(), req)
	if h.proved != 1 || r.Skipped {
		t.Errorf("proved = %d, skipped = %v: want the gate", h.proved, r.Skipped)
	}
}

// A box with no pinned URL adopts nothing, and its re-prove says why.
func TestNoPinnedURLAdoptsNothingAndSaysSo(t *testing.T) {
	repos := newNoteRepos(t)
	repos.upstream.Git("notes", "--ref=warden", "add", "-m", "signed: gated before the push", repos.sha)
	h := withAdopter(t, repos, "")
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	req := repos.request(t)
	v, ok := h.engine.confirmSkip(t.Context(), req, isolation.Policy{}, h.verdict, h.engine.readPriorNote(t.Context(), req), obs.Discard())
	if ok || !strings.Contains(v.Reason, "no remote URL is pinned") {
		t.Errorf("decision %s (%q), confirmed %v: want a re-prove naming the missing pin", v.Decision, v.Reason, ok)
	}
	if notesOf(repos, "box") != "" {
		t.Error("a note was adopted with no URL pinned")
	}
}
