package watch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// requests is the operator's retry requests, in memory.
type requests struct {
	pending  []run.RetryRequest
	asked    []string
	consumed []string
}

func (q *requests) Pending(repository string, _ time.Time) ([]run.RetryRequest, error) {
	q.asked = append(q.asked, repository)
	var out []run.RetryRequest
	for _, r := range q.pending {
		if r.Repository == repository && !contains(q.consumed, r.ID) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (q *requests) Consume(id string, _ time.Time) error {
	q.consumed = append(q.consumed, id)
	return nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func head(t *testing.T, f *fixture) string {
	t.Helper()
	return strings.TrimSpace(f.upstream.Git("rev-parse", "HEAD"))
}

// ADR 0018: a commit that failed and waits for its retry runs on the
// operator's request, at the next tick, once: the request is consumed when
// the run starts, and the tick after waits again.
func TestARetryRequestRunsAWaitingCommitOnce(t *testing.T) {
	f := newFixture(t)
	failing := *f.watcher.Engine
	failing.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error { return errors.New("gate failed") })
	f.watcher.Engine = &failing
	q := &requests{}
	f.watcher.Retries = q

	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	q.pending = []run.RetryRequest{{ID: "0123456789abcdef0123456789abcdef", Repository: "klarlabs-studio/kiln",
		Commit: head(t, f), Reason: "the disk was full", UID: 501}}

	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || res.Executed[0].Run == nil {
		t.Fatalf("the requested commit did not run: %+v", res)
	}
	r := res.Executed[0].Run
	if string(r.Trigger) != "requested" || r.Retry == nil || r.Retry.ID != q.pending[0].ID {
		t.Errorf("trigger %q, retry %+v", r.Trigger, r.Retry)
	}
	if len(q.consumed) != 1 || q.consumed[0] != q.pending[0].ID {
		t.Errorf("consumed %q, want the request once", q.consumed)
	}
	if len(q.asked) == 0 || q.asked[0] != "klarlabs-studio/kiln" {
		t.Errorf("asked for %q, want the box's own repository", q.asked)
	}

	res, err = f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 0 || len(res.Waiting) != 1 {
		t.Errorf("after the request was used: executed %d, waiting %d; want it waiting again", len(res.Executed), len(res.Waiting))
	}
}

// A request cannot add work the box would not do: a commit that is no head
// it watches is not built, and the request is not used up.
func TestARetryRequestForACommitTheBoxDoesNotWatchDoesNothing(t *testing.T) {
	f := newFixture(t)
	q := &requests{pending: []run.RetryRequest{{ID: "fedcba9876543210fedcba9876543210",
		Repository: "klarlabs-studio/kiln", Commit: strings.Repeat("a", 40)}}}
	f.watcher.Retries = q
	if _, err := f.watcher.Once(t.Context(), false); err != nil { // builds the head as usual
		t.Fatal(err)
	}
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 0 || len(q.consumed) != 0 {
		t.Errorf("executed %d, consumed %q: a request for an unwatched commit acted", len(res.Executed), q.consumed)
	}
}

// A built commit runs again on request, through the gate.
func TestARetryRequestRunsABuiltCommitThroughTheGate(t *testing.T) {
	f := newFixture(t)
	gated := 0
	eng := *f.watcher.Engine
	eng.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error { gated++; return nil })
	f.watcher.Engine = &eng
	q := &requests{}
	f.watcher.Retries = q
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	before := gated
	q.pending = []run.RetryRequest{{ID: "00112233445566778899aabbccddeeff", Repository: "klarlabs-studio/kiln", Commit: head(t, f)}}
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || gated != before+1 {
		t.Errorf("executed %d, gated %d more: a requested built commit must run its gate", len(res.Executed), gated-before)
	}
}

// A dry run shows what a request would do and uses nothing up.
func TestADryRunUsesNoRequest(t *testing.T) {
	f := newFixture(t)
	q := &requests{}
	f.watcher.Retries = q
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	q.pending = []run.RetryRequest{{ID: "0123456789abcdef0123456789abcdef", Repository: "klarlabs-studio/kiln", Commit: head(t, f)}}
	res, err := f.watcher.Once(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Executed) != 1 || len(q.consumed) != 0 {
		t.Errorf("dry run: executed %d, consumed %q", len(res.Executed), q.consumed)
	}
}
