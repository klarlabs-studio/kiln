package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/obs"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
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

// fullThenFree has every slot taken for its first busy asks, then one free.
type fullThenFree struct {
	mu   sync.Mutex
	busy int
}

func (f *fullThenFree) TryAcquire(string) (ports.BuildSlot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busy > 0 {
		f.busy--
		return nil, ports.ErrNoBuildSlot
	}
	return releaseNothing{}, nil
}

func (f *fullThenFree) Probe() error { return nil }

type releaseNothing struct{}

func (releaseNothing) Release() error { return nil }

// Review of #250: a webhook build is answered 202 before it is admitted, and
// no one resends it. A machine busy past the slot wait dropped a push to
// main or a tag for good on a box with no watch. It now asks again, keeping
// its place, until its background deadline.
func TestAWebhookBuildOnABusyMachineAsksAgain(t *testing.T) {
	srv, repo := newServer(t)
	srv.Admission.Slots = &fullThenFree{busy: 2}
	srv.Admission.SlotWait = 0
	srv.BusyRetry = 10 * time.Millisecond
	gates := 0
	prove := srv.Deps.Engine.Prover
	srv.Deps.Engine.Prover = ports.ProveFunc(func(ctx context.Context, r ports.ProveRequest) error {
		gates++
		return prove.Prove(ctx, r)
	})

	srv.startBackground(github.Job{SHA: repo.Head(), Event: isolation.EventPush, Ref: "refs/heads/main"})
	srv.background.Wait()
	if gates != 1 {
		t.Errorf("the gate ran %d time(s): want one, once the machine had a slot", gates)
	}
}

// Review of #250 (second round): the wait and the build shared one
// BackgroundTimeout, so a build admitted near the end of it was killed
// mid-gate, recorded as the box's fault. The wait has its own deadline and
// the build, once admitted, a whole BuildTimeout of its own.
func TestAWebhookBuildAdmittedLateGetsItsWholeBuildBudget(t *testing.T) {
	srv, repo := newServer(t)
	srv.Admission.Slots = &fullThenFree{busy: 3}
	srv.Admission.SlotWait = 0
	srv.BusyRetry = time.Millisecond
	srv.BuildTimeout = 30 * time.Second
	// The admission wait ends when the gate starts, not after real seconds
	// (#347): however long the polls before took, the build was admitted
	// late, at the very end of its wait.
	admission, endAdmission := context.WithCancel(context.Background())
	srv.admissionCtx = func() (context.Context, context.CancelFunc) { return admission, endAdmission }
	var buildErr error
	gates := 0
	prove := srv.Deps.Engine.Prover
	srv.Deps.Engine.Prover = ports.ProveFunc(func(ctx context.Context, r ports.ProveRequest) error {
		gates++
		endAdmission()
		// A cancelled parent cancels its children at once: no wait needed
		// to see whether the build's context hangs off the admission's.
		buildErr = ctx.Err()
		return prove.Prove(ctx, r)
	})

	srv.startBackground(github.Job{SHA: repo.Head(), Event: isolation.EventPush, Ref: "refs/heads/main"})
	srv.background.Wait()
	if gates != 1 {
		t.Fatalf("the gate ran %d time(s): want one, once admitted", gates)
	}
	if buildErr != nil {
		t.Errorf("the gate was cancelled with the admission wait: %v", buildErr)
	}
}

// The build budget still bounds the build: a hung gate is cancelled at it.
func TestAWebhookBuildIsBoundedByItsBuildBudget(t *testing.T) {
	srv, repo := newServer(t)
	// The budget covers the run's setup too, which on a loaded machine took
	// longer than a 100 ms budget: the gate was never reached and there was
	// nothing to see. Two seconds leave room for the setup; the gate hangs
	// far past them.
	srv.BuildTimeout = 2 * time.Second
	log := &recordingLog{Logger: obs.Discard()}
	srv.Log = log
	var buildErr error
	gated := false
	srv.Deps.Engine.Prover = ports.ProveFunc(func(ctx context.Context, _ ports.ProveRequest) error {
		gated = true
		select {
		case <-ctx.Done():
			buildErr = ctx.Err()
		case <-time.After(time.Minute):
		}
		return buildErr
	})

	srv.startBackground(github.Job{SHA: repo.Head(), Event: isolation.EventPush, Ref: "refs/heads/main"})
	srv.background.Wait()
	if !gated {
		t.Fatalf("the build never reached the gate: %v", log.errors)
	}
	if !errors.Is(buildErr, context.DeadlineExceeded) {
		t.Errorf("a hung gate ended with %v, want the build budget's deadline", buildErr)
	}
}
