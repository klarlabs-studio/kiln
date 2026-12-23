package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// statuses is warden's status publish, as the box would run it.
type statuses struct {
	can       bool
	err       error
	published []string
	// remoteAtPost is the remote's note when the status was asked for.
	remoteAtPost string
	b            *box
}

func (s *statuses) CanPublishStatus(context.Context) bool { return s.can }

func (s *statuses) PublishStatus(_ context.Context, _, _, sha string) error {
	s.published = append(s.published, sha)
	if s.b != nil {
		s.remoteAtPost = s.b.remote
	}
	return s.err
}

// postingStatus is unpublished, in a repository whose warden posts its own
// status, on a box that can ask warden to post it.
func postingStatus(t *testing.T) (*harness, *box, *statuses) {
	t.Helper()
	h, b := unpublished(t)
	b.postsStatus = true
	s := &statuses{can: true, b: b}
	h.engine.StatusPublisher = s
	return h, b, s
}

// #200: where warden posts its own status, a republish asks warden to post
// it for the note, once the note is on the remote; the gate runs once.
func TestARepublishPostsWardensStatusOnceTheNoteIsOnTheRemote(t *testing.T) {
	h, b, s := postingStatus(t)

	r, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if err != nil {
		t.Fatalf("Republish: %v", err)
	}
	if h.proved != 1 {
		t.Errorf("the gate ran %d times, want once", h.proved)
	}
	if len(s.published) != 1 || s.published[0] != sha {
		t.Fatalf("status published for %v, want %s once", s.published, sha)
	}
	if s.remoteAtPost != b.local {
		t.Errorf("the status was asked for while the remote held %q, not the note %q", s.remoteAtPost, b.local)
	}
	if r.Phase != run.PhaseSucceeded || !r.Republished {
		t.Errorf("run = %+v", r)
	}
	if c, ok := h.checks.Conclusions(ports.NameProve); !ok || c != ports.ConclusionSuccess {
		t.Errorf("prove check = %s (completed %v)", c, ok)
	}
}

// A box that cannot ask (a warden without the command, no pinned remote
// or keys, or no publisher at all) refuses as before, and runs nothing.
func TestABoxThatCannotPostTheStatusStillRefuses(t *testing.T) {
	for name, set := range map[string]func(h *harness, s *statuses){
		"no publisher":                 func(h *harness, _ *statuses) { h.engine.StatusPublisher = nil },
		"a warden without the command": func(_ *harness, s *statuses) { s.can = false },
	} {
		t.Run(name, func(t *testing.T) {
			h, b, s := postingStatus(t)
			set(h, s)
			_, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
			if !errors.Is(err, ErrNotRepublishable) {
				t.Fatalf("err = %v, want ErrNotRepublishable", err)
			}
			if b.pushes != 0 || len(s.published) != 0 {
				t.Errorf("pushed %d times, published %v", b.pushes, s.published)
			}
		})
	}
}

// A status warden could not post fails the run, visibly, and sends the
// commit back to the gate, whose own run posts it: never a loop of
// republishes for a status that does not land.
func TestAStatusThatDoesNotLandSendsTheCommitBackToTheGate(t *testing.T) {
	h, b, s := postingStatus(t)
	s.err = fmt.Errorf("%w: warden status publish exited 1", ports.ErrStatusUnpublished)

	r, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ports.ErrStatusUnpublished) {
		t.Fatalf("Republish = %v, want ErrStatusUnpublished", err)
	}
	if b.remote != b.local {
		t.Errorf("the note was not published: remote %q", b.remote)
	}
	if r == nil || r.Phase != run.PhaseFailed || r.RepublishRefused == "" {
		t.Fatalf("run = %+v, want failed and refused for the next republish", r)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c == ports.ConclusionSuccess {
		t.Error("posted success without warden's status")
	}
	if got := decide(t, h, pipeline(t)); got == Republish {
		t.Errorf("Decide = %v after the status failed: the next attempt must be the gate", got)
	}
}

// A repository whose warden posts no status needs none: the publisher is
// not asked.
func TestARepublishWithoutWardensStatusAsksForNone(t *testing.T) {
	h, _ := unpublished(t)
	s := &statuses{can: true}
	h.engine.StatusPublisher = s
	if _, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef)); err != nil {
		t.Fatalf("Republish: %v", err)
	}
	if len(s.published) != 0 {
		t.Errorf("asked warden to post a status where it posts none: %v", s.published)
	}
}

// mainStatus is warden's status setting on the remote default branch's
// tip, scripted: where `warden status publish` reads it (ADR 0015 §2.6).
type mainStatus struct {
	context string
	on      bool
	err     error
	asked   int
}

func (m *mainStatus) DefaultBranchStatusContext(context.Context, string, string) (string, bool, error) {
	m.asked++
	return m.context, m.on, m.err
}

// readingStatus is postingStatus on a box that reads the forge: the
// commit's own config names one context, the default branch another.
func readingStatus(t *testing.T, forge *forgeStatuses) (*harness, *statuses, *mainStatus) {
	t.Helper()
	h, _, s := postingStatus(t)
	h.engine.StatusConfig = &statusConfig{context: "ci / Test", on: true}
	m := &mainStatus{context: "warden/gate", on: true}
	h.engine.DefaultBranchStatus = m
	h.engine.Statuses = forge
	h.engine.statusWait = func(context.Context, time.Duration) error { return nil }
	return h, s, m
}

// After a republish, kiln reads warden's status from the forge as it does
// after a gate (#343), under the context warden posted it under: the
// default branch's, never the commit's own, which a fork can set to
// another required check's name. What it shows never changes the verdict.
func TestARepublishRecordsTheStatusUnderTheDefaultBranchsContext(t *testing.T) {
	for name, c := range map[string]struct {
		forge forgeStatuses
		want  run.GateStatus
	}{
		"success":     {forgeStatuses{state: "success", found: true}, run.GateStatusSuccess},
		"missing":     {forgeStatuses{then: []forgeAnswer{{}}}, run.GateStatusMissing},
		"read failed": {forgeStatuses{err: errors.New("github: 403")}, run.GateStatusUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			forge := c.forge
			h, _, _ := readingStatus(t, &forge)

			r, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
			if err != nil || r.Phase != run.PhaseSucceeded {
				t.Fatalf("Republish = %v, %+v: the forge's answer must not change the verdict", err, r)
			}
			if forge.context != "warden/gate" || forge.sha != sha {
				t.Errorf("read %q for %s, want the default branch's warden/gate for %s", forge.context, forge.sha, sha)
			}
			if r.GateStatus != c.want {
				t.Errorf("GateStatus = %q, want %q", r.GateStatus, c.want)
			}
		})
	}
}

// A default branch whose setting cannot be read, or that does not turn the
// status on as kiln reads it (one that only extends another), leaves the
// status unknown: kiln never reads it under the commit's own context or a
// guessed one.
func TestAnUnreadableDefaultBranchLeavesTheStatusUnknown(t *testing.T) {
	for name, set := range map[string]func(*mainStatus){
		"unreadable": func(m *mainStatus) { m.err = errors.New("remoteref: ask origin for HEAD: exit 128") },
		"not on":     func(m *mainStatus) { m.on = false },
	} {
		t.Run(name, func(t *testing.T) {
			forge := forgeStatuses{state: "success", found: true}
			h, _, m := readingStatus(t, &forge)
			set(m)

			r, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
			if err != nil || r.Phase != run.PhaseSucceeded {
				t.Fatalf("Republish = %v, %+v", err, r)
			}
			if r.GateStatus != run.GateStatusUnknown || forge.asked != 0 {
				t.Errorf("GateStatus = %q after %d forge reads; want unknown and no read under another context",
					r.GateStatus, forge.asked)
			}
		})
	}
}

// Warden exited non-zero, yet the forge shows its status as success. Kiln
// cannot tell from the exit code whether that success stands for the note
// (a post without a definite answer) or for a note that changed after it was
// posted, when warden's error post failed too (ADR 0015 §2.3): it says so in
// the failed check, names the context, and posts nothing under it itself.
func TestASuccessWardenDidNotConfirmIsNamedInTheFailedCheck(t *testing.T) {
	forge := forgeStatuses{state: "success", found: true}
	h, s, _ := readingStatus(t, &forge)
	s.err = fmt.Errorf("%w: warden status publish exited 1", ports.ErrStatusUnpublished)

	r, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ports.ErrStatusUnpublished) || r == nil || r.Phase != run.PhaseFailed {
		t.Fatalf("Republish = %v, %+v; want a failed run", err, r)
	}
	if c, _ := h.checks.Conclusions(ports.NameProve); c != ports.ConclusionFailure {
		t.Fatalf("prove check = %s, want failure", c)
	}
	summary := h.checks.Summary(ports.NameProve)
	for _, want := range []string{"warden/gate", "success", "did not confirm", "stale"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}
	if r.GateStatus != run.GateStatusSuccess {
		t.Errorf("GateStatus = %q, want the success the forge shows", r.GateStatus)
	}
}

// Where the forge shows no success, nothing is called stale: the summary
// says the status was not posted and that the gate posts it.
func TestAStatusThatDidNotLandIsNotCalledStale(t *testing.T) {
	forge := forgeStatuses{then: []forgeAnswer{{}}}
	h, s, _ := readingStatus(t, &forge)
	s.err = fmt.Errorf("%w: warden status publish exited 1", ports.ErrStatusUnpublished)

	_, _ = h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	summary := h.checks.Summary(ports.NameProve)
	if strings.Contains(summary, "stale") || strings.Contains(summary, "did not confirm") {
		t.Errorf("a status that did not land is called stale:\n%s", summary)
	}
	if !strings.Contains(summary, "gate") {
		t.Errorf("summary does not say the gate posts it:\n%s", summary)
	}
	if title := proveTitle(h); title != "gate passed, warden's status not posted" {
		t.Errorf("title = %q", title)
	}
}
