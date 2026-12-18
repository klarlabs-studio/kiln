package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/provenance"
)

// wardenAttesting runs git for real and stands in for warden: `attest`
// prints a statement naming the note it read for --commit from the
// refs/notes/warden of the directory it runs in, as warden does; `verify`
// passes a note that says it is signed.
type wardenAttesting struct{}

func (wardenAttesting) LookPath(name string) (string, error) { return name, nil }

func (wardenAttesting) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	if c.Name != "warden" {
		return execx.NewSystem().Run(ctx, c)
	}
	commit := ""
	for i, a := range c.Args {
		if a == "--commit" && i+1 < len(c.Args) {
			commit = c.Args[i+1]
		}
	}
	shown, err := execx.NewSystem().Run(ctx, execx.Cmd{Name: "git", Args: []string{"notes", "--ref=warden", "show", commit}, Dir: c.Dir})
	if err != nil {
		return execx.Result{}, &execx.ExitError{Code: 1}
	}
	switch c.Args[0] {
	case "attest":
		body, _ := json.Marshal(map[string]string{"note": shown.Output()})
		return execx.Result{Stdout: string(body)}, nil
	case "verify":
		if strings.HasPrefix(shown.Output(), "signed:") {
			return execx.Result{}, nil
		}
	}
	return execx.Result{}, &execx.ExitError{Code: 1}
}

// movingChecks moves the box's notes ref when the publish phase starts:
// after the run decided what its proof stands on, before the source summary
// is made.
type movingChecks struct {
	ports.Reporter
	onPublish func()
}

func (m movingChecks) Start(ctx context.Context, name, sha string) error {
	if name == ports.NamePublish && m.onPublish != nil {
		m.onPublish()
	}
	return m.Reporter.Start(ctx, name, sha)
}

func vsaNote(t *testing.T, vsa []byte) string {
	t.Helper()
	if len(vsa) == 0 {
		return ""
	}
	var got map[string]string
	if err := json.Unmarshal(vsa, &got); err != nil {
		t.Fatalf("source summary %q: %v", vsa, err)
	}
	return got["note"]
}

// #242: the source summary (warden's signed VSA) attached at publish was made
// from whatever the box's refs/notes/warden named then. A skipped push stood
// on one exact note (#213); a gate, a process it left behind, can point the
// ref at another signed note for the commit before the publish, and the
// artifact carried warden's signed summary of a proof the run never stood on.
func TestTheSourceSummaryIsMadeFromTheNoteTheRunStoodOn(t *testing.T) {
	for name, tc := range map[string]struct {
		skip     bool
		verified string // the note the run stands on
	}{
		"a skipped push": {skip: true, verified: "signed: the verified note"},
		"a proved push":  {skip: false, verified: "signed: this run's note"},
	} {
		t.Run(name, func(t *testing.T) {
			repos := newNoteRepos(t)
			repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: an older trusted note", repos.sha)
			older := repos.note(repos.box)
			h := withRealNotes(t, repos)
			h.engine.SourceAttester = provenance.NewWarden(wardenAttesting{}, "warden", []string{"trusted-key"})
			if tc.skip {
				repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", tc.verified, repos.sha)
				repos.box.Git("push", "-q", "-f", "origin", "refs/notes/warden:refs/notes/warden")
				h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
			} else {
				h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
					h.proved++
					repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", tc.verified, repos.sha)
					repos.box.Git("push", "-q", "-f", "origin", "refs/notes/warden:refs/notes/warden")
					return nil
				})
			}
			h.engine.Checks = movingChecks{Reporter: h.checks, onPublish: func() {
				repos.box.Git("notes", "--ref=warden", "add", "-f", "-C", older, repos.sha)
			}}
			request := repos.request(t)
			request.Event, request.Ref = isolation.EventPush, "refs/heads/main"

			r, err := h.engine.Execute(t.Context(), request)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if r.Skipped != tc.skip || h.published != 1 {
				t.Fatalf("skipped = %v, published = %d", r.Skipped, h.published)
			}
			if got := vsaNote(t, h.lastPub.SourceVSA); got != tc.verified {
				t.Errorf("the source summary was made from %q, want the note the run stood on, %q", got, tc.verified)
			}
			if stood := repos.box.Git("cat-file", "-p", r.ProofNote); stood != tc.verified || r.SourceNote != r.ProofNote {
				t.Errorf("recorded proof note %s (%q), source note %s", r.ProofNote, stood, r.SourceNote)
			}
		})
	}
}

// attesterFunc stands in for warden's source summary.
type attesterFunc func(note string) (ports.SourceSummary, error)

func (f attesterFunc) SourceAttestation(_ context.Context, _, _, _, note string) (ports.SourceSummary, error) {
	return f(note)
}

// A summary made from any note but the one the run stood on is not attached.
func TestASourceSummaryOfAnotherNoteIsNotAttached(t *testing.T) {
	repos := newNoteRepos(t)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: the verified note", repos.sha)
	repos.box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")
	h := withRealNotes(t, repos)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	asked := ""
	h.engine.SourceAttester = attesterFunc(func(note string) (ports.SourceSummary, error) {
		asked = note
		return ports.SourceSummary{VSA: []byte(`{"note":"other"}`), Note: strings.Repeat("e", 40)}, nil
	})
	request := repos.request(t)
	request.Event, request.Ref = isolation.EventPush, "refs/heads/main"

	r, err := h.engine.Execute(t.Context(), request)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if asked != repos.note(repos.box) {
		t.Errorf("asked for a summary of %q, want the verified note %s", asked, repos.note(repos.box))
	}
	if h.lastPub.SourceVSA != nil || r.SourceNote != "" {
		t.Errorf("attached %q (source note %q): it was made from another note", h.lastPub.SourceVSA, r.SourceNote)
	}
}

// Review of #246, N1: warden signs with its own key, silently, when it cannot
// use the SSH key the box names. A summary by another key than the box's is
// never shipped, and nor is the artifact without it: the publish fails, so
// the operator hears of it from the run, not from a consumer that rejects it.
func TestASummaryByAnotherKeyThanTheBoxsFailsThePublish(t *testing.T) {
	repos := newNoteRepos(t)
	repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: the verified note", repos.sha)
	repos.box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")
	h := withRealNotes(t, repos)
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	h.engine.SourceAttester = attesterFunc(func(string) (ports.SourceSummary, error) {
		return ports.SourceSummary{}, fmt.Errorf("%w: warden signed with its own key", ports.ErrSummarySigner)
	})
	request := repos.request(t)
	request.Event, request.Ref = isolation.EventPush, "refs/heads/main"

	r, err := h.engine.Execute(t.Context(), request)
	if !errors.Is(err, ports.ErrSummarySigner) || r.Phase != run.PhaseFailed {
		t.Fatalf("the run %s with %v: want the publish failed with ErrSummarySigner", r.Phase, err)
	}
	if h.published != 0 {
		t.Errorf("published %d artifacts without the summary the box signs", h.published)
	}
}

// A tree-keyed reuse stands on another commit's note: no summary of this
// commit's is attached, whatever its notes ref names.
func TestATreeReuseAttachesNoSourceSummary(t *testing.T) {
	h := newHarness(t)
	asked := 0
	h.engine.SourceAttester = attesterFunc(func(string) (ports.SourceSummary, error) {
		asked++
		return ports.SourceSummary{VSA: []byte(`{}`)}, nil
	})
	r := &run.Run{ProvenBy: strings.Repeat("b", 40), ProofNote: ""}
	if vsa, _ := h.engine.sourceSummary(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"), r, obs.Discard()); vsa != nil || asked != 0 {
		t.Errorf("attached %q, asked %d times", vsa, asked)
	}
	r = &run.Run{}
	if vsa, _ := h.engine.sourceSummary(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main"), r, obs.Discard()); vsa != nil || asked != 0 {
		t.Errorf("with no proof note: attached %q, asked %d times", vsa, asked)
	}
}

// Review of #246: the proof note on the two paths that stand on no note of
// this run's own push. A commit gated twice stands on the remote's note, run
// A's, accepted as that exact object: that is the note the summary is of. A
// local checkout with no remote stands on the note its gate wrote.
func TestTheProofNoteOnTheAcceptedRemoteAndNoRemotePaths(t *testing.T) {
	t.Run("the remote's note, accepted", func(t *testing.T) {
		repos := newNoteRepos(t)
		repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: run A", repos.sha)
		repos.box.Git("push", "-q", "origin", "refs/notes/warden:refs/notes/warden")
		first := repos.note(repos.box)
		h := withRealNotes(t, repos)
		h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
			h.proved++
			repos.box.Git("notes", "--ref=warden", "add", "-f", "-m", "signed: run B", repos.sha)
			return ports.ErrGatePassedUnpublished
		})
		r, err := h.engine.Execute(t.Context(), repos.request(t))
		if err != nil {
			t.Fatal(err)
		}
		if r.ProofNote != first {
			t.Errorf("proof note %s, want the remote's accepted note %s (run B's is %s)", r.ProofNote, first, repos.note(repos.box))
		}
	})
	t.Run("no remote", func(t *testing.T) {
		repos := newNoteRepos(t)
		repos.box.Git("remote", "remove", "origin")
		h := withRealNotes(t, repos)
		h.engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
			h.proved++
			repos.box.Git("notes", "--ref=warden", "add", "-m", "signed: this run's note", repos.sha)
			return nil
		})
		r, err := h.engine.Execute(t.Context(), repos.request(t))
		if err != nil {
			t.Fatal(err)
		}
		if want := repos.note(repos.box); r.ProofNote != want || want == "" {
			t.Errorf("proof note %q, want the note this run's gate wrote, %q", r.ProofNote, want)
		}
	})
}
