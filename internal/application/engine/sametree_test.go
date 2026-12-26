package engine

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// sameTrees is ADR 0021's check, answering what it was told to.
type sameTrees struct {
	finding ports.SameTreeFinding
	asked   []string
}

func (s *sameTrees) Evaluate(_ context.Context, _, sha string) ports.SameTreeFinding {
	s.asked = append(s.asked, sha)
	return s.finding
}

const sameTreeParent = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"

// sameTreeHarness is a box counting ADR 0021 dry, whose same-tree parent's
// note is the remote's.
func sameTreeHarness(t *testing.T, finding ports.SameTreeFinding) (*harness, *sameTrees, *notesBySHA) {
	t.Helper()
	h := newHarness(t)
	notes := &notesBySHA{
		local:  map[string]string{sameTreeParent: "note-p"},
		remote: map[string]string{sameTreeParent: "note-p"},
	}
	h.engine.Notes, h.engine.Republisher = notes, notes
	st := &sameTrees{finding: finding}
	h.engine.SameTree = st
	return h, st, notes
}

// ADR 0021, counted dry: a trusted push to the watched branch whose
// same-tree parent meets conditions 1 to 4, and whose note is the remote's,
// would have reused it. The gate runs all the same, and the run records
// which conditions are not recorded yet.
func TestADryCountRecordsAReuseAndStillRunsTheGate(t *testing.T) {
	h, st, _ := sameTreeHarness(t, ports.SameTreeFinding{Parent: sameTreeParent})

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if len(st.asked) != 1 {
		t.Fatalf("asked %d times, want once", len(st.asked))
	}
	got := r.SameTree
	if got == nil || !got.Would || got.Parent != sameTreeParent || got.StoppedBy != 0 ||
		!slices.Equal(got.Unrecorded, []int{5, 6}) {
		t.Fatalf("same_tree = %+v, want a reuse of %s with 5 and 6 unrecorded", got, sameTreeParent)
	}
	stored, err := h.store.Get(r.ID)
	if err != nil || stored.SameTree == nil || !stored.SameTree.Would {
		t.Errorf("the count is not in the ledger: %+v %v", stored, err)
	}
}

func TestADryCountRecordsWhatStoppedIt(t *testing.T) {
	h, _, _ := sameTreeHarness(t, ports.SameTreeFinding{Parent: sameTreeParent, StoppedBy: 4, Reason: "scope affected"})

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if got := r.SameTree; got == nil || got.Would || got.StoppedBy != 4 || got.Reason != "scope affected" {
		t.Errorf("same_tree = %+v, want stopped by 4 with its reason", got)
	}
}

// Condition 3 also needs the parent's note to be the remote's: a note only
// this box holds is no proof anybody else can check.
func TestADryCountNeedsTheParentsNoteOnTheRemote(t *testing.T) {
	h, _, notes := sameTreeHarness(t, ports.SameTreeFinding{Parent: sameTreeParent})
	notes.remote[sameTreeParent] = "another-note"

	r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	h.assertGated(t, r, err)
	if got := r.SameTree; got == nil || got.Would || got.StoppedBy != 3 {
		t.Errorf("same_tree = %+v, want stopped by 3: the note is not the remote's", got)
	}
}

// Condition 7: only a trusted push to the watched branch is counted.
func TestOnlyATrustedPushToTheWatchedBranchIsCounted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event isolation.Event
		fork  bool
		ref   string
	}{
		{"pull request", isolation.EventPullRequest, false, "refs/pull/7/head"},
		{"fork pull request", isolation.EventPullRequest, true, "refs/pull/7/head"},
		{"another branch", isolation.EventPush, false, "refs/heads/feature"},
		{"tag", isolation.EventTag, false, "refs/tags/v1.0.0"},
		// The event and the fork flag count on their own, whatever the ref.
		{"pull request claiming main", isolation.EventPullRequest, false, "refs/heads/main"},
		{"fork push to main", isolation.EventPush, true, "refs/heads/main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, _ := sameTreeHarness(t, ports.SameTreeFinding{Parent: sameTreeParent})
			r, _ := h.engine.Execute(t.Context(), proveOnly(t, tc.event, tc.fork, tc.ref))
			if len(st.asked) != 0 || (r != nil && r.SameTree != nil) {
				t.Errorf("counted: asked %v, same_tree %+v", st.asked, r.SameTree)
			}
		})
	}
}

// A run whose own note stood needs no count, and a box with the count off
// asks nothing.
func TestNoCountWhenTheCommitsOwnProofStandsOrTheCountIsOff(t *testing.T) {
	h := newHarness(t)
	st := &sameTrees{finding: ports.SameTreeFinding{Parent: sameTreeParent}}
	h.engine.SameTree = st
	h.verdict = ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "trusted note"}
	if _, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if len(st.asked) != 0 {
		t.Errorf("asked although the commit's own proof stood")
	}

	off := newHarness(t)
	r, err := off.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
	off.assertGated(t, r, err)
	if r.SameTree != nil {
		t.Errorf("same_tree = %+v on a box that does not count", r.SameTree)
	}
}

// hangingNotes is a remote that never answers: RemoteNote returns only when
// its context ends.
type hangingNotes struct{ *notesBySHA }

func (h hangingNotes) RemoteNote(ctx context.Context, _, _, _ string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// hangingSameTrees is a warden that never answers.
type hangingSameTrees struct{}

func (hangingSameTrees) Evaluate(ctx context.Context, _, _ string) ports.SameTreeFinding {
	<-ctx.Done()
	return ports.SameTreeFinding{StoppedBy: 3, Reason: "warden could not be asked: " + ctx.Err().Error()}
}

func shortSameTreeDeadline(t *testing.T) {
	t.Helper()
	saved := sameTreeDeadline
	sameTreeDeadline = 100 * time.Millisecond
	t.Cleanup(func() { sameTreeDeadline = saved })
}

// The count has one deadline of its own: a remote or a warden that never
// answers stops the count, recorded as the condition it was checking, and
// the gate runs on time. The run itself does not fail.
func TestADryCountThatRunsOutOfTimeNeverHoldsUpTheGate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(h *harness, notes *notesBySHA)
		condition int
	}{
		{"remote never answers", func(h *harness, notes *notesBySHA) {
			h.engine.Republisher = hangingNotes{notes}
		}, 3},
		{"warden never answers", func(h *harness, _ *notesBySHA) {
			h.engine.SameTree = hangingSameTrees{}
		}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortSameTreeDeadline(t)
			h, _, notes := sameTreeHarness(t, ports.SameTreeFinding{Parent: sameTreeParent})
			tc.setup(h, notes)

			start := time.Now()
			r, err := h.engine.Execute(t.Context(), proveOnly(t, isolation.EventPush, false, "refs/heads/main"))
			if took := time.Since(start); took > 10*time.Second {
				t.Fatalf("the run took %s: the count held up the gate", took)
			}
			// The harness's gate writes no note of its own, which the run
			// reports after the gate; nothing of it may come from the count.
			if err != nil && (strings.Contains(err.Error(), "same-tree") || strings.Contains(err.Error(), "ran out") ||
				strings.Contains(err.Error(), "deadline")) {
				t.Fatalf("the count failed the run: %v", err)
			}
			h.assertGated(t, r, err)
			got := r.SameTree
			if got == nil || got.Would || got.StoppedBy != tc.condition || !strings.Contains(got.Reason, "ran out") {
				t.Errorf("same_tree = %+v, want stopped by %d, ran out of time", got, tc.condition)
			}
		})
	}
}
