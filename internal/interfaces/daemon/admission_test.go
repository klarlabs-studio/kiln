package daemon

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// fullMachine is a machine with every build slot taken.
type fullMachine struct{ tries int }

func (f *fullMachine) TryAcquire(string) (ports.BuildSlot, error) {
	f.tries++
	return nil, ports.ErrNoBuildSlot
}

func (f *fullMachine) Probe() error { return ports.ErrNoBuildSlot }

// #196: kilnd's runs took no build slot and no load check: a run sent to
// kilnd built beside whatever held the machine's slot. It now waits in the
// same line by the same rules, and a machine still full refuses with 503 and
// Retry-After, as `kiln run` exits busy.
func TestAKilndRunWaitsForABuildSlot(t *testing.T) {
	srv, _ := newServer(t)
	if dir := srv.Deps.Env.SlotDir; dir == "" || !strings.HasPrefix(dir, os.TempDir()) && !strings.Contains(dir, "/T/") {
		t.Fatalf("the server's build line is %q, not the test's own", dir)
	}
	machine := &fullMachine{}
	srv.Admission.Slots = machine
	srv.Admission.SlotWait = 0
	gates := 0
	prove := srv.Deps.Engine.Prover
	srv.Deps.Engine.Prover = ports.ProveFunc(func(ctx context.Context, r ports.ProveRequest) error {
		gates++
		return prove.Prove(ctx, r)
	})

	rec := do(t, srv, http.MethodPost, "/v1/run",
		[]byte(`{"sha":"HEAD","event":"push","ref":"refs/heads/main"}`), bearer())
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("code = %d, Retry-After %q, body = %s; want 503 on a full machine",
			rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if gates != 0 {
		t.Errorf("the gate ran %d time(s) on a full machine", gates)
	}
	if machine.tries == 0 && !strings.Contains(rec.Body.String(), "slot") {
		t.Errorf("the machine's slots were never asked")
	}
}
