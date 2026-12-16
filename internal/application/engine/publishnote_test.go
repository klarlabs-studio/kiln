package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// noteBox is a box whose warden could not push its note: kiln's own push,
// with the box's token, is what puts it on the remote.
type noteBox struct {
	local       string
	onRemote    bool
	pushErr     error
	postsStatus bool
	pushes      int
}

func (b *noteBox) Published(context.Context, string, string, string) (bool, error) {
	return b.onRemote, nil
}

func (b *noteBox) LocalNote(context.Context, string, string) (string, error) {
	return b.local, nil
}

func (b *noteBox) PushNote(context.Context, string, string, string, string) error {
	b.pushes++
	if b.pushErr != nil {
		return b.pushErr
	}
	b.onRemote = true
	return nil
}

func (b *noteBox) RemoteNoteMatches(context.Context, string, string, string, string) (bool, error) {
	return b.onRemote, nil
}

func (b *noteBox) RemoteNote(context.Context, string, string, string) (string, error) {
	if !b.onRemote {
		return "", nil
	}
	return b.local, nil
}

func (b *noteBox) WardenPostsStatus(context.Context, string, string) (bool, error) {
	return b.postsStatus, nil
}

func withNoteBox(t *testing.T, b *noteBox) *harness {
	t.Helper()
	h := newHarness(t)
	h.engine.Notes = b
	h.engine.Republisher = b
	h.proveErr = ports.ErrGatePassedUnpublished
	h.onProve = func() { b.local = "note-this-gate" }
	return h
}

// #193 review: warden's push runs in the gate's environment, which must not
// hold kiln's token, so on an HTTPS box it fails. Kiln then publishes the note
// warden wrote in this run, with its own git, and the run counts.
func TestKilnPublishesTheNoteWardenCouldNotPush(t *testing.T) {
	b := &noteBox{}
	h := withNoteBox(t, b)

	r, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/118/head"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if r.Phase != run.PhaseSucceeded || h.proved != 1 || b.pushes != 1 {
		t.Errorf("phase = %s, proved = %d, pushes = %d", r.Phase, h.proved, b.pushes)
	}
}

// Warden posts its own status only from a run in which it pushed the note:
// a note kiln pushed would leave that status missing, so kiln does not, and
// the run fails as before (#79).
func TestKilnLeavesTheNoteAloneWhereWardenPostsItsStatus(t *testing.T) {
	b := &noteBox{postsStatus: true}
	h := withNoteBox(t, b)

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/118/head"))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) || b.pushes != 0 {
		t.Errorf("err = %v, pushes = %d", err, b.pushes)
	}
}

func TestAPushKilnCouldNotMakeIsAVisibleFailure(t *testing.T) {
	b := &noteBox{pushErr: errors.New("the remote holds a different note for this commit")}
	h := withNoteBox(t, b)

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/118/head"))
	if !errors.Is(err, ports.ErrProvenanceUnpublished) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(h.checks.Summary(ports.NameProve), "different note") {
		t.Errorf("summary = %s", h.checks.Summary(ports.NameProve))
	}
}

// A fork's gate publishes nothing, and kiln does not publish for it.
func TestKilnPublishesNothingForAFork(t *testing.T) {
	b := &noteBox{}
	h := withNoteBox(t, b)

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, true, "refs/pull/7/head")); err != nil {
		t.Fatal(err)
	}
	if b.pushes != 0 {
		t.Errorf("pushes = %d", b.pushes)
	}
}
