package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// changingNotes is the box's note as each read finds it: notes[i] for the
// i-th read, the last one from then on. The remote holds "trusted-note".
type changingNotes struct {
	remoteNotes
	reads int
	notes []string
}

func (n *changingNotes) LocalNote(context.Context, string, string) (string, error) {
	i := min(n.reads, len(n.notes)-1)
	n.reads++
	return n.notes[i], nil
}

func (n *changingNotes) RemoteNoteMatches(_ context.Context, _, _, _, note string) (bool, error) {
	return note == "trusted-note", nil
}

// slotlessHarness is a same-repository pull request whose commit carries
// a note the box verifies as trusted and the remote holds: the case a run
// needs no build slot for (#398).
func slotlessHarness(t *testing.T) (*harness, *changingNotes) {
	t.Helper()
	h := newHarness(t)
	n := &changingNotes{remoteNotes: remoteNotes{published: true}, notes: []string{"trusted-note"}}
	h.engine.Notes, h.engine.Republisher = n, n
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	return h, n
}

func slotlessReq(t *testing.T) Request {
	t.Helper()
	r := req(t, isolation.EventPullRequest, false, "refs/pull/7/head")
	r.Slotless = true
	return r
}

// nothingHappened fails t unless the run left no trace: no gate, no record,
// no check on the commit.
func nothingHappened(t *testing.T, h *harness, r *run.Run, err error) {
	t.Helper()
	if !errors.Is(err, ErrNeedsSlot) {
		t.Fatalf("err = %v, want ErrNeedsSlot", err)
	}
	if r != nil {
		t.Errorf("returned run %+v, want none", r)
	}
	if h.proved != 0 {
		t.Errorf("the gate ran %d time(s) without a slot", h.proved)
	}
	if runs, _ := h.store.List(); len(runs) != 0 {
		t.Errorf("the ledger holds %d run(s), want none: the job goes back unstarted", len(runs))
	}
	if h.checks.Started(ports.NameProve) {
		t.Error("a check was posted for a run that never started")
	}
}

// #398: a pull request whose own note is trusted and on the remote runs
// to its skip without a build slot.
func TestATrustedPullRequestRunsWithoutASlot(t *testing.T) {
	h, _ := slotlessHarness(t)
	r, err := h.engine.Execute(t.Context(), slotlessReq(t))
	if err != nil {
		t.Fatal(err)
	}
	if h.proved != 0 || !r.Skipped || r.ProofNote != "trusted-note" {
		t.Errorf("proved = %d, skipped = %v, note = %q: want the note's skip", h.proved, r.Skipped, r.ProofNote)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionSuccess {
		t.Errorf("prove check = %s, want success", c)
	}
}

// Whatever would need more than the note's skip gives the job back before
// anything is recorded or posted, and the gate never runs without a slot.
func TestASlotlessRunGivesBackWhatNeedsASlot(t *testing.T) {
	withPipeline := func(yaml string) func(*testing.T, *harness, *Request) {
		return func(t *testing.T, _ *harness, r *Request) {
			p, err := config.Parse(strings.NewReader(yaml))
			if err != nil {
				t.Fatal(err)
			}
			r.Pipeline = p
		}
	}
	cases := []struct {
		name string
		set  func(*testing.T, *harness, *Request)
	}{
		{"no trusted note", func(_ *testing.T, h *harness, _ *Request) {
			h.verdict = ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no note"}
		}},
		{"the note is only on the box", func(_ *testing.T, h *harness, _ *Request) {
			h.engine.Notes.(*changingNotes).published = false
		}},
		{"a task routed for the event", withPipeline(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
prove: {from: warden}
tasks:
  lint-docs: {on: [pull_request], run: "true"}
`)},
		{"a service beside the gate", withPipeline(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
prove: {from: warden}
services:
  db: {image: "postgres:16"}
`)},
		{"a push", func(_ *testing.T, _ *harness, r *Request) {
			r.Event, r.Ref = isolation.EventPush, "refs/heads/main"
		}},
		{"a push that only proves", func(t *testing.T, h *harness, r *Request) {
			withPipeline(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
prove: {from: warden}
`)(t, h, r)
			r.Event, r.Ref = isolation.EventPush, "refs/heads/main"
		}},
		{"publish routed for pull requests", withPipeline(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove, publish]
prove: {from: warden}
publish:
  - kind: image
    image: ghcr.io/x/y
    tags: [sha, latest]
`)},
		{"no note publication to confirm the note on", func(_ *testing.T, h *harness, _ *Request) {
			h.engine.Notes = nil
		}},
		{"a tag", func(_ *testing.T, _ *harness, r *Request) {
			r.Event, r.Ref = isolation.EventTag, "refs/tags/v1.0.0"
		}},
		{"a fork", func(_ *testing.T, _ *harness, r *Request) { r.Fork = true }},
		{"an invalid request", func(_ *testing.T, _ *harness, r *Request) { r.SHA = "" }},
		{"the operator asked for the gate", func(_ *testing.T, _ *harness, r *Request) {
			r.Retry = &run.RetryRequest{ID: "r1", Reason: "flaky"}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _ := slotlessHarness(t)
			r := slotlessReq(t)
			c.set(t, h, &r)
			got, err := h.engine.Execute(t.Context(), r)
			nothingHappened(t, h, got, err)
		})
	}
}

// The note the skip rests on disappears or changes between the box's
// first read and the verification: the job goes back unstarted, and the
// run that takes a slot decides again.
func TestANoteThatChangesBeforeTheSlotlessRunGivesTheJobBack(t *testing.T) {
	for name, notes := range map[string][]string{
		"it disappears": {"trusted-note", ""},
		"it changes":    {"trusted-note", "another-note"},
		"it was absent": {""},
	} {
		t.Run(name, func(t *testing.T) {
			h, n := slotlessHarness(t)
			n.notes = notes
			got, err := h.engine.Execute(t.Context(), slotlessReq(t))
			nothingHappened(t, h, got, err)
		})
	}
}

// The slotless run keeps the skip it decided before it was recorded: it
// does not ask again, so a note gone only after that decision still ends
// in the decided skip, and no gate runs.
func TestASlotlessRunKeepsTheSkipItDecided(t *testing.T) {
	h, n := slotlessHarness(t)
	n.notes = []string{"trusted-note", "trusted-note", ""}
	r, err := h.engine.Execute(t.Context(), slotlessReq(t))
	if err != nil {
		t.Fatal(err)
	}
	if !r.Skipped || h.proved != 0 {
		t.Errorf("skipped = %v, proved = %d: want the decided skip", r.Skipped, h.proved)
	}
}

// unreadableNotes cannot read the box's notes.
type unreadableNotes struct{ changingNotes }

func (*unreadableNotes) LocalNote(context.Context, string, string) (string, error) {
	return "", errors.New("notes ref unreadable")
}

// With no note of its own to confirm, the job is given back before warden
// verifies anything: a pull request waiting for a slot is tried every
// tick, and must cost no verification then.
func TestNoOwnNoteGivesTheJobBackBeforeVerifying(t *testing.T) {
	cases := map[string]func(*harness){
		"nothing to publish a note to": func(h *harness) { h.engine.Notes = nil },
		"the box's note is unreadable": func(h *harness) {
			u := &unreadableNotes{changingNotes{remoteNotes: remoteNotes{published: true}}}
			h.engine.Notes, h.engine.Republisher = u, u
		},
		"the commit has no note": func(h *harness) {
			h.engine.Notes.(*changingNotes).notes = []string{""}
		},
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			h, _ := slotlessHarness(t)
			set(h)
			verified := 0
			h.engine.Provenance = verifierFunc(func() ports.ProvenanceResult {
				verified++
				return h.verdict
			})
			got, err := h.engine.Execute(t.Context(), slotlessReq(t))
			nothingHappened(t, h, got, err)
			if verified != 0 {
				t.Errorf("warden verified %d time(s)", verified)
			}
		})
	}
}
