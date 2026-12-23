package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// box is the note state of a box and its remote, as git would hold it: the
// local note's object id, the remote's, and what a push does to the remote.
type box struct {
	local, remote string
	pushErr       error
	matchErr      error
	postsStatus   bool
	pushes        int
	matched       int
	gitCalls      int
	// pushDeadline is the push's deadline, zero for none.
	pushDeadline time.Time
}

func (b *box) Published(context.Context, string, string, string) (bool, error) {
	return b.remote != "", nil
}

func (b *box) LocalNote(context.Context, string, string) (string, error) {
	b.gitCalls++
	return b.local, nil
}

func (b *box) PushNote(ctx context.Context, _, _, _, note string) error {
	b.pushDeadline, _ = ctx.Deadline()
	b.gitCalls++
	b.pushes++
	if b.pushErr != nil {
		return b.pushErr
	}
	if note != b.local {
		return errors.New("the box's note is not the one asked for")
	}
	if b.remote == "" {
		b.remote = note
	}
	return nil
}

func (b *box) RemoteNoteMatches(_ context.Context, _, _, _, note string) (bool, error) {
	b.gitCalls++
	b.matched++
	if b.matchErr != nil {
		return false, b.matchErr
	}
	return note != "" && b.remote == note, nil
}

func (b *box) RemoteNote(context.Context, string, string, string) (string, error) {
	b.gitCalls++
	return b.remote, nil
}

func (b *box) WardenPostsStatus(context.Context, string, string) (bool, error) {
	b.gitCalls++
	return b.postsStatus, nil
}

const prRef = "refs/pull/118/head"

// unpublished runs a gate that passes and whose note reaches the remote
// neither through warden nor through kiln's own push in the same run: the
// state #188 starts from, one expensive gate already spent.
func unpublished(t *testing.T) (*harness, *box) {
	t.Helper()
	return unpublishedOn(t, &box{})
}

// unpublishedOn is unpublished on the box b, set up before the gate runs.
func unpublishedOn(t *testing.T, b *box) (*harness, *box) {
	t.Helper()
	h := newHarness(t)
	b.pushErr = errors.New("could not read Username for 'https://github.com'")
	h.engine.Notes = b
	h.engine.Republisher = b
	h.onProve = func() { b.local = "note-777240e" }
	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("first run: %v, want ErrProvenanceUnpublished", err)
	}
	if h.proved != 1 || r.Note != "note-777240e" {
		t.Fatalf("proved = %d, recorded note = %q", h.proved, r.Note)
	}
	b.pushErr, b.pushes, b.gitCalls = nil, 0, 0
	// The box's note is now verifiable: signed, trusted, full scope.
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "warden note is signed by a trusted key"}
	return h, b
}

func decide(t *testing.T, h *harness, p config.Pipeline) Verdict {
	t.Helper()
	v, _ := Decide(h.store, sha, prRef, time.Now().Add(time.Minute), h.engine.Inputs(p))
	return v
}

// #188: the gate passed, its signed note could not be pushed. The next
// attempt publishes that note and posts the result; the gate runs once.
func TestAnUnpublishedProofIsPublishedWithoutASecondGate(t *testing.T) {
	h, b := unpublished(t)
	if v := decide(t, h, pipeline(t)); v != Republish {
		t.Fatalf("Decide = %v, want Republish", v)
	}

	r, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if err != nil {
		t.Fatalf("Republish: %v", err)
	}
	if h.proved != 1 {
		t.Errorf("the gate ran %d times, want once", h.proved)
	}
	if b.pushes != 1 || b.remote != b.local {
		t.Errorf("pushes = %d, remote = %q", b.pushes, b.remote)
	}
	if r.Phase != run.PhaseSucceeded || !r.Republished || !r.Skipped {
		t.Errorf("run = %+v", r)
	}
	if r.Timing == nil || r.Timing.Publication == "" || r.Timing.Gate != "" {
		t.Errorf("timing = %+v, want publication time and no gate time", r.Timing)
	}
	// Why it ran, written out (#192): a republish, the commit's second attempt.
	if string(r.Trigger) != "republish" || r.Attempt != 2 {
		t.Errorf("trigger %q, attempt %d; want \"republish\", 2", r.Trigger, r.Attempt)
	}
	if c, ok := h.checks.Conclusions(ports.NameProve); !ok || c != ports.ConclusionSuccess {
		t.Errorf("prove check = %s (completed %v)", c, ok)
	}
	if !AlreadyBuilt(h.store, sha, prRef) {
		t.Error("the commit is not built after its proof was published")
	}
}

// The remote is read only after the push: a success is posted for a note
// that is on the remote and is the one this box verified.
func TestARepublishPostsNothingBeforeTheRemoteIsVerified(t *testing.T) {
	h, b := unpublished(t)
	b.matchErr = errors.New("ls-remote: connection reset")

	r, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err = %v", err)
	}
	if r.Phase != run.PhaseFailed || r.Cause != run.CauseProvenance || !r.Republished {
		t.Errorf("run = %+v", r)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c == ports.ConclusionSuccess {
		t.Error("posted success without seeing the note on the remote")
	}
}

// A remote holding a different note for the commit is a conflict to show,
// never one to force: the push is refused and the run fails visibly.
func TestARemoteWithAnotherNoteIsAVisibleFailure(t *testing.T) {
	h, b := unpublished(t)
	b.pushErr = errors.New("! [rejected] refs/notes/warden -> refs/notes/warden (fetch first)")

	_, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("err = %v", err)
	}
	if b.matched != 0 {
		t.Error("read the remote after a refused push")
	}
	if !strings.Contains(h.checks.Summary(ports.NameProve), "rejected") {
		t.Errorf("summary = %s", h.checks.Summary(ports.NameProve))
	}
	if h.proved != 1 {
		t.Errorf("proved = %d", h.proved)
	}
	// It does not spin: a failed republish waits out the usual backoff.
	if v, _ := Decide(h.store, sha, prRef, time.Now().Add(time.Minute), h.engine.Inputs(pipeline(t))); v != Backoff {
		t.Errorf("Decide after a failed republish = %v, want Backoff", v)
	}
	if v, _ := Decide(h.store, sha, prRef, time.Now().Add(RetryCap+time.Minute), h.engine.Inputs(pipeline(t))); v != Republish {
		t.Errorf("Decide once due = %v, want Republish", v)
	}
}

// The push landed and the process died before posting the status. The next
// attempt finds the note already there, posts, and still runs no gate.
func TestACrashAfterTheProofLandedCompletesOnTheNextAttempt(t *testing.T) {
	h, b := unpublished(t)
	b.remote = b.local // the note is on the remote
	b.pushes = 0
	crashed := run.New(sha, prRef, "pull_request", false, "")
	crashed.Phase = run.PhaseProving
	crashed.Republished = true
	if err := h.store.Save(crashed); err != nil {
		t.Fatal(err)
	}
	if v := decide(t, h, pipeline(t)); v != Republish {
		t.Fatalf("Decide = %v, want Republish", v)
	}

	r, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if err != nil {
		t.Fatalf("Republish: %v", err)
	}
	if r.Phase != run.PhaseSucceeded || h.proved != 1 {
		t.Errorf("phase = %s, proved = %d", r.Phase, h.proved)
	}
	if c, ok := h.checks.Conclusions(ports.NameProve); !ok || c != ports.ConclusionSuccess {
		t.Errorf("prove check = %s", c)
	}
}

// Anything short of an exact, valid, trusted, full-scope proof under the
// same inputs is not published: the engine refuses before touching the
// remote, the ledger or a check, and the caller runs the gate.
func TestOnlyAnExactTrustedProofIsRepublished(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*harness, *box) Request
	}{
		{"untrusted, unsigned, partial or missing note", func(h *harness, _ *box) Request {
			// The exact note object is what a republish verifies (#213).
			h.verdict = ports.ProvenanceResult{Decision: ports.DecisionReprove,
				Reason: "unverified: the note attests an affected-scope run"}
			h.noteVerdict = h.verdict
			return req(t, isolation.EventPullRequest, false, prRef)
		}},
		{"changed inputs", func(h *harness, _ *box) Request {
			h.engine.KilnVersion = "a newer kiln"
			return req(t, isolation.EventPullRequest, false, prRef)
		}},
		{"another commit", func(_ *harness, _ *box) Request {
			r := req(t, isolation.EventPullRequest, false, prRef)
			r.SHA = "0000000def567890"
			return r
		}},
		{"a fork", func(_ *harness, _ *box) Request {
			return req(t, isolation.EventPullRequest, true, prRef)
		}},
		{"warden posts its own status", func(_ *harness, b *box) Request {
			b.postsStatus = true
			return req(t, isolation.EventPullRequest, false, prRef)
		}},
		{"the event also publishes artifacts", func(_ *harness, _ *box) Request {
			return req(t, isolation.EventPush, false, prRef)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, b := unpublished(t)
			before, _ := h.store.List()
			rq := tc.setup(h, b)

			_, err := h.engine.Republish(t.Context(), rq)
			if !errors.Is(err, ErrNotRepublishable) {
				t.Fatalf("err = %v, want ErrNotRepublishable", err)
			}
			if b.pushes != 0 || b.remote != "" {
				t.Errorf("pushed %d times", b.pushes)
			}
			if after, _ := h.store.List(); len(after) != len(before) {
				t.Errorf("ledger grew from %d to %d runs", len(before), len(after))
			}
			if c, _ := h.checks.Conclusions(ports.NameProve); c == ports.ConclusionSuccess {
				t.Error("posted success")
			}
		})
	}
}

// Changed inputs make the proof stale: Decide asks for the gate, not a
// republish.
func TestStaleInputsGoBackToTheGate(t *testing.T) {
	h, _ := unpublished(t)
	h.engine.KilnVersion = "a newer kiln"
	if v := decide(t, h, pipeline(t)); v == Republish {
		t.Error("Decide = Republish under changed inputs")
	}
}

// A gate run records where its time went: queued for the machine, gating,
// and confirming the note on the remote.
func TestAGateRunReportsItsTimesSeparately(t *testing.T) {
	h := withNotes(newHarness(t), &remoteNotes{published: true})
	rq := req(t, isolation.EventPullRequest, false, prRef)
	rq.Queued = 3 * time.Minute

	r, err := h.engine.Execute(t.Context(), rq)
	if err != nil {
		t.Fatal(err)
	}
	if r.Timing == nil || r.Timing.Queue != "3m0s" || r.Timing.Gate == "" || r.Timing.Publication == "" {
		t.Errorf("timing = %+v", r.Timing)
	}
}

// countingVerifier counts how often warden verify would have run.
type countingVerifier struct {
	calls  int
	result ports.ProvenanceResult
}

func (v *countingVerifier) Verify(context.Context, string, string, isolation.Policy) ports.ProvenanceResult {
	v.calls++
	return v.result
}

// VerifyNote counts warden verify of one exact note object, which is what a
// republish asks (#213).
func (v *countingVerifier) VerifyNote(context.Context, string, string, string, isolation.Policy) ports.ProvenanceResult {
	v.calls++
	return v.result
}

// Review of #202: warden verify and git run with the box's credentials. A
// binary or git configuration an untrusted run planted must stop the
// republish before either runs, as it stops Execute.
func TestARepublishChecksTheGuardsBeforeRunningAnything(t *testing.T) {
	for name, set := range map[string]func(*harness){
		"tool guard": func(h *harness) { h.engine.ToolGuard = &tools{verifyErr: errPlanted} },
		"git guard":  func(h *harness) { h.engine.GitGuard = &guard{cleanErr: ports.ErrGitTampered} },
	} {
		t.Run(name, func(t *testing.T) {
			h, b := unpublished(t)
			v := &countingVerifier{result: h.verdict}
			h.engine.Provenance, h.engine.NoteVerifier = v, v
			set(h)

			_, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
			if err == nil {
				t.Fatal("republished past a refusing guard")
			}
			if v.calls != 0 || b.gitCalls != 0 {
				t.Errorf("before the guard: %d verify, %d git calls", v.calls, b.gitCalls)
			}
		})
	}
}

// The note pushed is the very note the failed run's gate wrote under the
// checked inputs. A note rewritten since — an older or newer gate's, another
// policy's — is not republished, even if warden verify accepts it.
func TestANoteChangedSinceTheFailedRunIsNotRepublished(t *testing.T) {
	h, b := unpublished(t)
	b.local = "note-from-another-gate"

	_, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ErrNotRepublishable) {
		t.Fatalf("err = %v", err)
	}
	if b.pushes != 0 {
		t.Errorf("pushed %d times", b.pushes)
	}
}

// #213: the ref-based verify passing says only that the box's notes ref held
// a trusted note when warden read it. The note republished is the failed run's
// exact object, so that object is what must verify.
func TestARepublishRefusesWhenTheExactNoteDoesNotVerify(t *testing.T) {
	h, b := unpublished(t)
	h.engine.NoteVerifier = noteVerifierFunc(func(note string) ports.ProvenanceResult {
		if note == "note-777240e" {
			return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "unsigned note"}
		}
		return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	})

	_, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ErrNotRepublishable) {
		t.Fatalf("err = %v, want ErrNotRepublishable", err)
	}
	if b.pushes != 0 || b.remote != "" {
		t.Errorf("pushed %d times", b.pushes)
	}
}

// A refusal is recorded on the failed run, so the next tick goes to the gate
// rather than asking warden verify the same question again.
func TestARefusalIsRememberedUntilTheGateRunsAgain(t *testing.T) {
	h, _ := unpublished(t)
	v := &countingVerifier{result: ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "untrusted signer"}}
	h.engine.Provenance, h.engine.NoteVerifier = v, v

	if _, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef)); !errors.Is(err, ErrNotRepublishable) {
		t.Fatalf("err = %v", err)
	}
	if got := decide(t, h, pipeline(t)); got == Republish {
		t.Error("Decide still says Republish after a recorded refusal")
	}
	if _, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef)); !errors.Is(err, ErrNotRepublishable) {
		t.Fatalf("second err = %v", err)
	}
	if v.calls != 1 {
		t.Errorf("warden verify ran %d times, want once", v.calls)
	}
}
