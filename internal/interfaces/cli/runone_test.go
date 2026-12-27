package cli

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/admission"
	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// heldSlots is a machine whose every build slot is held by another job.
type heldSlots struct{ tries int }

func (s *heldSlots) TryAcquire(string) (ports.BuildSlot, error) {
	s.tries++
	return nil, ports.ErrNoBuildSlot
}

func (*heldSlots) Probe() error { return ports.ErrNoBuildSlot }

// trustedNote is the box's note for the commit, verified as trusted and
// held by the remote too.
type trustedNote struct{}

func (trustedNote) Published(context.Context, string, string, string) (bool, error) { return true, nil }
func (trustedNote) LocalNote(context.Context, string, string) (string, error)       { return "note", nil }
func (trustedNote) PushNote(context.Context, string, string, string, string) error {
	return errors.New("trustedNote: nothing to push")
}

func (trustedNote) RemoteNoteMatches(context.Context, string, string, string, string) (bool, error) {
	return true, nil
}
func (trustedNote) RemoteNote(context.Context, string, string, string) (string, error) {
	return "note", nil
}
func (trustedNote) WardenPostsStatus(context.Context, string, string) (bool, error) { return true, nil }

type verdictOf ports.ProvenanceResult

func (v verdictOf) Verify(context.Context, string, string, isolation.Policy) ports.ProvenanceResult {
	return ports.ProvenanceResult(v)
}

func (v verdictOf) VerifyNote(context.Context, string, string, string, isolation.Policy) ports.ProvenanceResult {
	return ports.ProvenanceResult(v)
}

// #398 for kiln run: a pull request whose own trusted note stands in for
// its gate runs while every slot is held; anything else still waits for a
// slot, and here is told the machine is busy.
func TestKilnRunSkipsATrustedPullRequestWithoutASlot(t *testing.T) {
	skip := verdictOf{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
	reprove := verdictOf{Decision: ports.DecisionReprove, Reason: "no note"}
	cases := []struct {
		name     string
		event    isolation.Event
		ref      string
		verdict  verdictOf
		wantBusy bool
	}{
		{"a trusted pull request", isolation.EventPullRequest, "refs/pull/7/head", skip, false},
		{"a pull request without a trusted note", isolation.EventPullRequest, "refs/pull/7/head", reprove, true},
		{"a push with a trusted note", isolation.EventPush, "refs/heads/main", skip, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := config.Parse(strings.NewReader(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  pull_request: [prove]
  push: [prove]
prove: {from: warden}
`))
			if err != nil {
				t.Fatal(err)
			}
			proved := 0
			ledger := store.NewMemory()
			deps := &boot.Deps{Dir: t.TempDir(), Pipeline: p, Engine: engine.New(engine.Engine{
				Prover: ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
					proved++
					return nil
				}),
				Provenance: c.verdict, NoteVerifier: c.verdict,
				Notes: trustedNote{}, Republisher: trustedNote{},
				Store: ledger, Log: obs.Discard(),
			})}
			slots := &heldSlots{}
			gate := slotGate{Gate: admission.Gate{Slots: slots}}

			err = runOne(t.Context(), deps, IO{Out: io.Discard, Err: io.Discard}, gate, ports.QueueEntry{},
				c.event, strings.Repeat("a", 40), false, c.ref, nil, new(bool))

			var exit *exitError
			busy := errors.As(err, &exit) && exit.code == ExitBusy
			if busy != c.wantBusy {
				t.Fatalf("err = %v, want busy %v", err, c.wantBusy)
			}
			if proved != 0 {
				t.Errorf("the gate ran %d time(s) with no slot free", proved)
			}
			runs, _ := ledger.List()
			if c.wantBusy && len(runs) != 0 {
				t.Errorf("a busy run left %d record(s)", len(runs))
			}
			if !c.wantBusy && (len(runs) != 1 || !runs[0].Skipped || slots.tries != 0) {
				t.Errorf("runs = %d, slot tries = %d: want one skipped run that asked for no slot", len(runs), slots.tries)
			}
		})
	}
}
