package watch

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/forge"
	"go.klarlabs.de/kiln/internal/domain/isolation"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// slotlessFixture is a box watching main with pull request 9 open, whose
// commits carry a note the box verifies as trusted and the remote holds,
// on a machine whose every build slot is held by another job.
func slotlessFixture(t *testing.T) (*fixture, string, *fakeSlots, *int) {
	t.Helper()
	f, pr := staleFixture(t)
	slots := &fakeSlots{free: 0}
	f.watcher.Admission.Slots = slots
	proved := 0
	eng := *f.watcher.Engine
	notes := &boxNotes{published: true, gates: 1}
	eng.Notes, eng.Republisher = notes, notes
	eng.Provenance, eng.NoteVerifier = trusted{}, trusted{}
	eng.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		proved++
		return nil
	})
	f.watcher.Engine = &eng
	// Same-repository pull requests: a fork's is never granted a skip.
	f.watcher.Forge = &fakeForge{open: []forge.Pull{{Number: 9}}}
	return f, pr, slots, &proved
}

func executedOf(res Result, sha string) *Outcome {
	for i := range res.Executed {
		if res.Executed[i].Job.SHA == sha {
			return &res.Executed[i]
		}
	}
	return nil
}

func deferredHas(res Result, sha string) bool {
	for _, j := range res.Deferred {
		if j.SHA == sha {
			return true
		}
	}
	return false
}

// #398: a pull request whose commit carries a trusted note completes while
// every slot is held, without waiting for one. The branch push, which
// still builds, waits for its slot.
func TestATrustedPullRequestCompletesWhileEverySlotIsHeld(t *testing.T) {
	f, pr, slots, proved := slotlessFixture(t)
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	got := executedOf(res, pr)
	if got == nil || got.Err != nil || got.Run == nil || !got.Run.Skipped {
		t.Fatalf("pull request 9: %+v, want a skipped run", got)
	}
	if *proved != 0 {
		t.Errorf("the gate ran %d time(s)", *proved)
	}
	if slots.held != 0 {
		t.Errorf("%d slot(s) held after the tick", slots.held)
	}
	main := f.upstream.Git("rev-parse", "main")
	if executedOf(res, main) != nil {
		t.Error("the branch push ran without a slot")
	}
}

// Without a trusted note, or with another phase routed for its event, the
// pull request waits for a slot like any build, and nothing runs.
func TestAPullRequestThatNeedsMoreThanItsNoteWaitsForASlot(t *testing.T) {
	cases := map[string]func(*fixture){
		"no trusted note": func(f *fixture) {
			f.watcher.Engine.Provenance = untrusted{}
		},
		"a task routed for pull requests": func(f *fixture) {
			f.watcher.Pipeline.Tasks = map[string]config.Task{
				"docs": {On: []string{"pull_request"}, Run: "true"},
			}
		},
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			f, pr, _, proved := slotlessFixture(t)
			set(f)
			res, err := f.watcher.Once(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			if got := executedOf(res, pr); got != nil {
				t.Fatalf("pull request 9 ran without a slot: %+v", got)
			}
			if !deferredHas(res, pr) {
				t.Errorf("pull request 9 not deferred: %+v", res.Deferred)
			}
			if *proved != 0 {
				t.Errorf("the gate ran %d time(s) with no slot free", *proved)
			}
			if runs, _ := f.store.List(); len(runs) != 0 {
				t.Errorf("the ledger holds %d run(s), want none", len(runs))
			}
		})
	}
}

// changingNote is a note that is gone by the box's second read: it was
// there when the run began and is not by the time warden has verified it.
type changingNote struct {
	boxNotes
	reads atomic.Int32
}

func (n *changingNote) LocalNote(context.Context, string, string) (string, error) {
	if n.reads.Add(1) == 1 {
		return "note-1", nil
	}
	return "", nil
}

// The note disappears between the first read and the verification: the
// job is given back unstarted, and with a slot free the gate runs in it.
// Never a gate without a slot.
func TestANoteThatDisappearsBeforeTheSlotlessRunTakesTheSlotPath(t *testing.T) {
	f, pr, slots, proved := slotlessFixture(t)
	slots.free = 2
	n := &changingNote{boxNotes: boxNotes{published: true, gates: 1}}
	f.watcher.Engine.Notes, f.watcher.Engine.Republisher = n, n
	f.watcher.Engine.Prover = ports.ProveFunc(func(_ context.Context, req ports.ProveRequest) error {
		if slots.held == 0 {
			t.Errorf("gate for %s ran without a slot", req.SHA)
		}
		*proved++
		return nil
	})
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	got := executedOf(res, pr)
	if got == nil || got.Run == nil || got.Run.Skipped {
		t.Fatalf("pull request 9: %+v, want a gate run in a slot", got)
	}
	if *proved == 0 {
		t.Error("no gate ran")
	}
}

// countingVerifier counts how many verifications run at once.
type countingVerifier struct {
	now, most atomic.Int32
	calls     atomic.Int32
}

func (c *countingVerifier) Verify(context.Context, string, string, isolation.Policy) ports.ProvenanceResult {
	c.calls.Add(1)
	n := c.now.Add(1)
	for {
		m := c.most.Load()
		if n <= m || c.most.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(20 * time.Millisecond)
	c.now.Add(-1)
	return ports.ProvenanceResult{Decision: ports.DecisionSkipped, Reason: "signed by a trusted key"}
}

// Slotless runs cannot load the machine by themselves: on one box they run
// one at a time, however many pull requests and ticks there are, each
// tick holding the repository as a slot run's does.
func TestSlotlessRunsOnOneBoxRunOneAtATime(t *testing.T) {
	f, _, _, _ := slotlessFixture(t)
	open := []forge.Pull{{Number: 9}}
	for n := 10; n < 14; n++ {
		f.pullRef(n, "pr"+strconv.Itoa(n)+".txt")
		open = append(open, forge.Pull{Number: n})
	}
	f.watcher.Forge = &fakeForge{open: open}
	counter := &countingVerifier{}
	f.watcher.Engine.Provenance = counter

	var wg sync.WaitGroup
	for range 4 {
		w := *f.watcher
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.tickLocked(t.Context(), false); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if counter.calls.Load() == 0 {
		t.Fatal("no slotless run happened")
	}
	if m := counter.most.Load(); m > 1 {
		t.Errorf("%d slotless runs at once on one box, want one at a time", m)
	}
}

type untrusted struct{}

func (untrusted) Verify(context.Context, string, string, isolation.Policy) ports.ProvenanceResult {
	return ports.ProvenanceResult{Decision: ports.DecisionReprove, Reason: "no trusted note"}
}

// The operator asked for the gate again (ADR 0018): a trusted note does
// not stand in for it, so the pull request takes a slot and its gate runs.
func TestARetryRequestedPullRequestTakesASlotForItsGate(t *testing.T) {
	f, pr, slots, proved := slotlessFixture(t)
	slots.free = 2
	at := time.Now()
	f.watcher.Now = func() time.Time { return at }
	gateFails := true
	f.watcher.Engine.Provenance = untrusted{}
	f.watcher.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		*proved++
		if gateFails {
			return errors.New("gate failed")
		}
		return nil
	})
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	gateFails = false
	f.watcher.Engine.Provenance = trusted{}
	f.watcher.Retries = &requests{pending: []run.RetryRequest{{ID: "0123456789abcdef0123456789abcdef",
		Repository: "klarlabs-studio/kiln", Commit: pr, Reason: "flaky", UID: 501}}}
	before := *proved

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	got := executedOf(res, pr)
	if got == nil || got.Run == nil || got.Run.Skipped || got.Run.Retry == nil {
		t.Fatalf("pull request 9: %+v, want the requested gate", got)
	}
	if *proved == before {
		t.Error("the requested gate did not run")
	}
}

// A pull request waiting for a slot is tried slotless on every tick. With
// no note of its own on the box (nor on the remote to bring in), it can
// never be confirmed, so it is given back before warden verifies anything:
// five such pull requests over two ticks cost no verification.
func TestPullRequestsWithoutANoteAreGivenBackBeforeAnyVerification(t *testing.T) {
	f, _, _, _ := slotlessFixture(t)
	open := []forge.Pull{{Number: 9}}
	for n := 10; n < 14; n++ {
		f.pullRef(n, "pr"+strconv.Itoa(n)+".txt")
		open = append(open, forge.Pull{Number: n})
	}
	f.watcher.Forge = &fakeForge{open: open}
	none := &boxNotes{}
	f.watcher.Engine.Notes, f.watcher.Engine.Republisher = none, none
	counter := &countingVerifier{}
	f.watcher.Engine.Provenance = counter

	for tick := range 2 {
		res, err := f.watcher.Once(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Executed) != 0 {
			t.Fatalf("tick %d ran %d job(s) with every slot held", tick+1, len(res.Executed))
		}
	}
	if n := counter.calls.Load(); n != 0 {
		t.Errorf("warden verified %d time(s) for pull requests with no note", n)
	}
}
