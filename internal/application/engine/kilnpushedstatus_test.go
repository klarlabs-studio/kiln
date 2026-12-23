package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// gateNote is the note the gate writes in these tests.
const gateNote = "note-777240e"

// postingGate is a box whose warden posts its own status and cannot push
// its note from inside the gate, while kiln's own git can, on a box that can
// ask warden to post the status for an existing note (#355). The commit's
// own config names another check, as a fork's could.
func postingGate(t *testing.T) (*harness, *box, *statuses, *mainStatus, *forgeStatuses) {
	t.Helper()
	h := newHarness(t)
	b := &box{postsStatus: true}
	h.engine.Notes, h.engine.Republisher = b, b
	h.onProve = func() { b.local = gateNote }
	m := &mainStatus{tip: mainTip, context: "warden/gate", on: true}
	s := &statuses{can: true, b: b, pushesAtCheck: -1, main: m}
	forge := &forgeStatuses{state: "success", found: true}
	h.engine.StatusPublisher = s
	h.engine.DefaultBranchStatus = m
	h.engine.Statuses = forge
	h.engine.StatusConfig = &statusConfig{context: "ci / Test", on: true}
	h.engine.statusWait = func(context.Context, time.Duration) error { return nil }
	return h, b, s, m, forge
}

// #355: the gate passed and warden could not push its note. Kiln pushes it
// and asks warden to post its status for it in the same run, in the
// republish's order: the pinned remote checked before the push, the push
// confirmed, the default branch read once and given to warden as its
// anchor, then the forge read under that context. The run succeeds; no
// republish is needed.
func TestAGateRunPostsWardensStatusForTheNoteKilnPushed(t *testing.T) {
	h, b, s, m, forge := postingGate(t)

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if r.Phase != run.PhaseSucceeded || r.Note != gateNote {
		t.Errorf("run = phase %s, note %q; want succeeded with the gate's note", r.Phase, r.Note)
	}
	if b.remote != gateNote || b.pushes != 1 {
		t.Errorf("remote %q after %d pushes, want the gate's note once", b.remote, b.pushes)
	}
	if len(s.published) != 1 || s.published[0] != sha || len(s.anchors) != 1 || s.anchors[0] != mainTip {
		t.Errorf("status asked for %v with anchors %q, want %s once, anchored to %s", s.published, s.anchors, sha, mainTip)
	}
	if s.remoteAtPost != gateNote {
		t.Errorf("the status was asked for while the remote held %q", s.remoteAtPost)
	}
	if s.pushesAtCheck != 0 {
		t.Errorf("the pinned remote was checked after %d pushes, want before any", s.pushesAtCheck)
	}
	if m.asked != 1 || s.mainReadsAtPost != 1 {
		t.Errorf("the default branch was read %d times, %d before warden; want once, before", m.asked, s.mainReadsAtPost)
	}
	if forge.context != "warden/gate" || r.GateStatus != run.GateStatusSuccess {
		t.Errorf("GateStatus %q read under %q, want success under the default branch's warden/gate, not the commit's",
			r.GateStatus, forge.context)
	}
	if b.pushDeadline.IsZero() || !s.postDeadline.Equal(b.pushDeadline) || !m.deadline.Equal(b.pushDeadline) ||
		!s.checkDeadline.Equal(b.pushDeadline) {
		t.Errorf("deadlines: remote check %v, push %v, status %v, default branch read %v; want one shared",
			s.checkDeadline, b.pushDeadline, s.postDeadline, m.deadline)
	}
	if c, ok := h.checks.Conclusions(ports.NameProve); !ok || c != ports.ConclusionSuccess {
		t.Errorf("prove check = %s (completed %v)", c, ok)
	}
	if got := decide(t, h, pipeline(t)); got == Republish {
		t.Errorf("Decide = %v: the commit is settled, nothing to republish", got)
	}
}

// A clone whose remote is not the box's pinned one gets nothing pushed:
// the note is recorded and the run fails unpublished, as before #355.
func TestAGateRunPushesNothingToARemoteThatIsNotThePinnedOne(t *testing.T) {
	h, b, s, _, _ := postingGate(t)
	s.remoteErr = fmt.Errorf("%w: the clone's remote \"origin\" is not the box's pinned remote", ports.ErrStatusUnpublished)

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("Execute = %v, want ErrProvenanceUnpublished", err)
	}
	if b.pushes != 0 || b.remote != "" || len(s.published) != 0 {
		t.Errorf("pushed %d times (remote %q), published %v", b.pushes, b.remote, s.published)
	}
	if r.Note != gateNote {
		t.Errorf("recorded note %q, want the gate's", r.Note)
	}
}

// A box that cannot ask warden for the status keeps #356's behaviour: the
// note recorded, nothing pushed, and the republish decides.
func TestAGateRunOnABoxThatCannotAskPushesNothing(t *testing.T) {
	h, b, s, _, _ := postingGate(t)
	s.can = false

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("Execute = %v, want ErrProvenanceUnpublished", err)
	}
	if b.pushes != 0 || len(s.published) != 0 || r.Note != gateNote {
		t.Errorf("pushed %d times, published %v, recorded %q", b.pushes, s.published, r.Note)
	}
}

// A status that did not land in the gate run fails it, the note out and
// recorded, and is retried exactly once by a republish: no gate runs for
// it. That republish posting it settles the commit; failing too, it is
// refused, and the next attempt is the gate.
func TestAStatusTheGateRunCouldNotPostIsRetriedOnceByARepublish(t *testing.T) {
	failed := fmt.Errorf("%w: warden status publish exited 1", ports.ErrStatusUnpublished)
	for name, c := range map[string]struct {
		retry    error
		settled  bool
		nextGate bool
	}{
		"the retry posts it": {nil, true, false},
		"the retry fails":    {failed, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			h, b, s, _, _ := postingGate(t)
			s.err = failed

			r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
			if !errors.Is(err, ports.ErrStatusUnpublished) {
				t.Fatalf("Execute = %v, want ErrStatusUnpublished", err)
			}
			if b.remote != gateNote || r.Note != gateNote || r.RepublishRefused != "" {
				t.Fatalf("remote %q, recorded %q, refused %q: want the note out and recorded, not refused",
					b.remote, r.Note, r.RepublishRefused)
			}
			if got := decide(t, h, pipeline(t)); got != Republish {
				t.Fatalf("Decide = %v, want one Republish", got)
			}

			s.err = c.retry
			_, err = h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
			if (err == nil) != c.settled {
				t.Fatalf("Republish = %v, want settled %v", err, c.settled)
			}
			if h.proved != 1 {
				t.Errorf("the gate ran %d times, want once", h.proved)
			}
			if got := decide(t, h, pipeline(t)); (got == Republish) && c.nextGate {
				t.Errorf("Decide = %v after the retry failed: the next attempt must be the gate", got)
			}
		})
	}
}
