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
	// remoteErr is the pinned-remote check's answer; pushesAtCheck the
	// box's pushes when it was asked, -1 when it never was.
	remoteErr     error
	pushesAtCheck int
	// anchors are the --trusted-anchor of each post, "" for none.
	anchors []string
	// main, when set, is the default branch's reader; mainReadsAtPost is
	// how often it had been asked when warden was.
	main            *mainStatus
	mainReadsAtPost int
	// checkDeadline is the pinned-remote check's deadline, zero for none.
	checkDeadline time.Time
	// postDeadline is the post's deadline, zero for none.
	postDeadline time.Time
	// remoteAtPost is the remote's note when the status was asked for.
	remoteAtPost string
	b            *box
}

func (s *statuses) CanPublishStatus(context.Context) bool { return s.can }

func (s *statuses) PinnedRemote(ctx context.Context, _, _ string) error {
	s.checkDeadline, _ = ctx.Deadline()
	if s.b != nil {
		s.pushesAtCheck = s.b.pushes
	}
	return s.remoteErr
}

func (s *statuses) PublishStatus(ctx context.Context, _, _, sha, anchor string) error {
	s.anchors = append(s.anchors, anchor)
	if s.main != nil {
		s.mainReadsAtPost = s.main.asked
	}
	s.postDeadline, _ = ctx.Deadline()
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
	// Warden posts its status from the start: the gate run that could not
	// push its note is the one that must record it.
	h, b := unpublishedOn(t, &box{postsStatus: true})
	s := &statuses{can: true, b: b, pushesAtCheck: -1}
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
	if s.pushesAtCheck != 0 {
		t.Errorf("the pinned remote was checked after %d pushes, want before any", s.pushesAtCheck)
	}
	if r.Phase != run.PhaseSucceeded || !r.Republished {
		t.Errorf("run = %+v", r)
	}
	if c, ok := h.checks.Conclusions(ports.NameProve); !ok || c != ports.ConclusionSuccess {
		t.Errorf("prove check = %s (completed %v)", c, ok)
	}
}

// #200 review A: where warden posts its own status and this box cannot ask
// warden to post it for an existing note, the gate run that could not push
// its note still records it, after the same checks as any note kiln would
// push, so a republish can find it; and that run pushes nothing itself,
// since a note pushed there would leave warden's status missing.
func TestAGateRunWhoseWardenPostsItsStatusRecordsItsNoteAndPushesNothing(t *testing.T) {
	h := newHarness(t)
	b := &box{postsStatus: true, pushErr: errors.New("could not read Username for 'https://github.com'")}
	h.engine.Notes, h.engine.Republisher = b, b
	h.onProve = func() { b.local = "note-777240e" }

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("Execute = %v, want ErrProvenanceUnpublished", err)
	}
	if r.Note != "note-777240e" {
		t.Errorf("recorded note = %q, want the gate's note-777240e", r.Note)
	}
	if b.pushes != 0 {
		t.Errorf("kiln pushed the note %d times in a run whose warden posts its status", b.pushes)
	}
}

// A note that does not verify, or that changed while it was verified, is
// not recorded where warden posts its status either.
func TestAnUnverifiedNoteIsNotRecordedWhereWardenPostsItsStatus(t *testing.T) {
	for name, set := range map[string]func(h *harness, b *box){
		"does not verify": func(h *harness, _ *box) {
			h.noteVerdict = ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "unsigned"}
		},
		"changed while verified": func(h *harness, b *box) {
			h.engine.NoteVerifier = noteVerifierFunc(func(string) ports.ProvenanceResult {
				b.local = "note-planted"
				return h.noteVerdict
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b := &box{postsStatus: true, pushErr: errors.New("could not read Username for 'https://github.com'")}
			h.engine.Notes, h.engine.Republisher = b, b
			h.onProve = func() { b.local = "note-777240e" }
			set(h, b)

			r, _ := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
			if r == nil || r.Note != "" {
				t.Errorf("recorded note %q for a note kiln would not push", r.Note)
			}
			if b.pushes != 0 {
				t.Errorf("pushed %d times", b.pushes)
			}
		})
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

// #200 review C: where a status will be posted, a clone whose remote is not
// the box's pinned one, by its fetch or a push URL, is refused before
// anything is pushed, and the refusal is recorded, so the next attempt is
// the gate.
func TestARemoteThatIsNotThePinnedOneIsRefusedBeforeThePush(t *testing.T) {
	h, b, s := postingStatus(t)
	s.remoteErr = fmt.Errorf("%w: the clone's remote \"origin\" is not the box's pinned remote", ports.ErrStatusUnpublished)

	_, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef))
	if !errors.Is(err, ErrNotRepublishable) {
		t.Fatalf("Republish = %v, want ErrNotRepublishable", err)
	}
	if b.pushes != 0 || b.remote != "" || len(s.published) != 0 {
		t.Errorf("pushed %d times (remote %q), published %v", b.pushes, b.remote, s.published)
	}
	if got := decide(t, h, pipeline(t)); got == Republish {
		t.Errorf("Decide = %v after the refusal: the next attempt must be the gate", got)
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
	tip     string
	context string
	on      bool
	err     error
	asked   int
	// deadline is the read's deadline, zero for none.
	deadline time.Time
}

func (m *mainStatus) DefaultBranchStatusContext(ctx context.Context, _, _ string) (ports.DefaultBranchStatus, error) {
	m.deadline, _ = ctx.Deadline()
	m.asked++
	return ports.DefaultBranchStatus{Tip: m.tip, Context: m.context, On: m.on}, m.err
}

// readingStatus is postingStatus on a box that reads the forge: the
// commit's own config names one context, the default branch another.
func readingStatus(t *testing.T, forge *forgeStatuses) (*harness, *statuses, *mainStatus) {
	t.Helper()
	h, _, s := postingStatus(t)
	h.engine.StatusConfig = &statusConfig{context: "ci / Test", on: true}
	m := &mainStatus{tip: mainTip, context: "warden/gate", on: true}
	h.engine.DefaultBranchStatus = m
	s.main = m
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
	// A default branch kiln could not read anchors nothing: warden reads
	// it itself, and kiln records unknown.
	forge := forgeStatuses{state: "success", found: true}
	h, s, m := readingStatus(t, &forge)
	m.err = errors.New("remoteref: ask origin for HEAD: exit 128")
	if _, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef)); err != nil {
		t.Fatalf("Republish: %v", err)
	}
	if len(s.anchors) != 1 || s.anchors[0] != "" {
		t.Errorf("anchors = %q, want warden asked once with none", s.anchors)
	}
}

// mainTip is the default branch's tip in these tests.
const mainTip = "cccccccccccccccccccccccccccccccccccccccc"

// #200 review E: warden and kiln read the status setting from the same
// default-branch commit. Kiln reads the tip once, before it asks warden,
// and gives it to warden as --trusted-anchor, so a main that moves between
// the two reads cannot leave kiln reading under another context.
func TestWardenAndKilnReadTheSameDefaultBranchTip(t *testing.T) {
	forge := forgeStatuses{state: "success", found: true}
	h, s, m := readingStatus(t, &forge)

	if _, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef)); err != nil {
		t.Fatalf("Republish: %v", err)
	}
	if len(s.anchors) != 1 || s.anchors[0] != mainTip {
		t.Errorf("warden was given anchors %q, want the tip kiln read, %s", s.anchors, mainTip)
	}
	if m.asked != 1 || s.mainReadsAtPost != 1 {
		t.Errorf("the default branch was read %d times, %d of them before warden; want once, before",
			m.asked, s.mainReadsAtPost)
	}
	if forge.context != "warden/gate" {
		t.Errorf("read the forge under %q, want the anchored tip's warden/gate", forge.context)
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

// #200 review D: RepublishTimeout bounds one republish, not each step: the
// push, warden's status and the reads after it share one deadline, set when
// the republish starts its remote work.
func TestOneRepublishSharesOneDeadline(t *testing.T) {
	forge := forgeStatuses{state: "success", found: true}
	h, s, m := readingStatus(t, &forge)
	b := h.engine.Republisher.(*box)

	started := time.Now()
	if _, err := h.engine.Republish(t.Context(), req(t, isolation.EventPullRequest, false, prRef)); err != nil {
		t.Fatalf("Republish: %v", err)
	}
	finished := time.Now()
	if b.pushDeadline.IsZero() || s.postDeadline.IsZero() || m.deadline.IsZero() {
		t.Fatalf("deadlines: push %v, status %v, default branch read %v; want one each",
			b.pushDeadline, s.postDeadline, m.deadline)
	}
	if !s.postDeadline.Equal(b.pushDeadline) || !m.deadline.Equal(b.pushDeadline) {
		t.Errorf("deadlines differ: push %v, status %v, default branch read %v",
			b.pushDeadline, s.postDeadline, m.deadline)
	}
	if b.pushDeadline.Before(started.Add(RepublishTimeout)) || b.pushDeadline.After(finished.Add(RepublishTimeout)) {
		t.Errorf("the deadline %v is not RepublishTimeout after the republish began (%v to %v)",
			b.pushDeadline, started, finished)
	}
}
