package watch

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
)

const (
	mainRef = "refs/heads/main"
	tagRef  = "refs/tags/v1.0.0"
	firstID = "0123456789abcdef0123456789abcdef"
	otherID = "fedcba9876543210fedcba9876543210"
)

// twoRefs is a box whose tracked branch and release tag sit on one commit,
// each having published, or failed at publish, as fail says. It returns the
// fixture, the requests it reads, and how often each ref has published since.
func twoRefs(t *testing.T, fail map[string]bool) (*fixture, *requests, map[string]int) {
	t.Helper()
	f := newFixture(t)
	releases(t, f, publishingYAML)
	published := map[string]int{}
	failing := true
	eng := *f.watcher.Engine
	eng.Publisher = ports.PublishFunc(func(_ context.Context, req ports.PublishRequest) (ports.PublishResult, error) {
		if failing && fail[req.Ref] {
			return ports.PublishResult{}, errors.New("registry refused the push")
		}
		published[req.Ref]++
		return ports.PublishResult{Digest: "sha256:abc", Tags: []string{"ghcr.io/x/y:1.0.0"}, Signed: true}, nil
	})
	f.watcher.Engine = &eng
	f.watcher.Pipeline = publishingPipeline(t)
	q := &requests{}
	f.watcher.Retries = q
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	f.upstream.Tag("v1.0.0") // after the baseline, so the box builds it
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{mainRef, tagRef} {
		if want := 1; !fail[ref] && published[ref] != want {
			t.Fatalf("%s published %d times before the request, want %d", ref, published[ref], want)
		}
	}
	failing = false // a retry now succeeds
	clear(published)
	return f, q, published
}

func ask(t *testing.T, f *fixture, q *requests, ids ...string) Result {
	t.Helper()
	for _, id := range ids {
		q.pending = append(q.pending, run.RetryRequest{ID: id, Repository: "klarlabs-studio/kiln", Commit: head(t, f)})
	}
	res, err := f.watcher.Once(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func executedRefs(res Result) []string {
	var refs []string
	for _, o := range res.Executed {
		refs = append(refs, o.Job.Ref)
	}
	return refs
}

func waitingRefs(res Result) []string {
	var refs []string
	for _, w := range res.Waiting {
		refs = append(refs, w.Job.Ref)
	}
	return refs
}

// #322 re-review: a release tag sits on main's head. main published, the
// tag failed at publish: the request runs the tag, and main publishes
// nothing more.
func TestARetryRequestRunsTheFailedTagBesideASucceededBranch(t *testing.T) {
	f, q, published := twoRefs(t, map[string]bool{tagRef: true})
	res := ask(t, f, q, firstID)
	if got := executedRefs(res); !slices.Equal(got, []string{tagRef}) {
		t.Errorf("executed %v, want only the tag", got)
	}
	if published[mainRef] != 0 || published[tagRef] != 1 {
		t.Errorf("published %v, want the tag once and main not at all", published)
	}
	if !slices.Equal(q.consumed, []string{firstID}) {
		t.Errorf("consumed %v, want the request used once", q.consumed)
	}
}

// The reverse: main failed, the tag published. Only main runs.
func TestARetryRequestRunsTheFailedBranchBesideASucceededTag(t *testing.T) {
	f, q, published := twoRefs(t, map[string]bool{mainRef: true})
	res := ask(t, f, q, firstID)
	if got := executedRefs(res); !slices.Equal(got, []string{mainRef}) {
		t.Errorf("executed %v, want only main", got)
	}
	if published[tagRef] != 0 || published[mainRef] != 1 {
		t.Errorf("published %v, want main once and the tag not at all", published)
	}
	if !slices.Equal(q.consumed, []string{firstID}) {
		t.Errorf("consumed %v, want the request used once", q.consumed)
	}
}

// Both failed: one request runs the first in the tick's job order (the
// tracked branch, then tags, then pull requests); the other ref keeps
// waiting for its own retry. A second request runs it.
func TestOneRetryRequestPerFailedRef(t *testing.T) {
	f, q, _ := twoRefs(t, map[string]bool{mainRef: true, tagRef: true})
	res := ask(t, f, q, firstID)
	if got := executedRefs(res); !slices.Equal(got, []string{mainRef}) {
		t.Errorf("executed %v, want main, the first in job order", got)
	}
	if got := waitingRefs(res); !slices.Equal(got, []string{tagRef}) {
		t.Errorf("waiting %v, want the tag waiting for its own retry", got)
	}

	f2, q2, published := twoRefs(t, map[string]bool{mainRef: true, tagRef: true})
	res = ask(t, f2, q2, firstID, otherID)
	if got := executedRefs(res); !slices.Equal(got, []string{mainRef, tagRef}) {
		t.Errorf("two requests executed %v, want main and the tag", got)
	}
	if published[mainRef] != 1 || published[tagRef] != 1 || len(q2.consumed) != 2 {
		t.Errorf("published %v, consumed %v: want each ref once, both requests used", published, q2.consumed)
	}
}

// The failed ref's run is deferred (no build slot): the request stays for
// the next tick, and the succeeded ref beside it does not use it up.
func TestADeferredRetryKeepsItsRequestBesideASucceededRef(t *testing.T) {
	f, q, published := twoRefs(t, map[string]bool{tagRef: true})
	slots := &fakeSlots{free: 0}
	f.watcher.Admission.Slots = slots
	res := ask(t, f, q, firstID)
	if len(res.Executed) != 0 || len(q.consumed) != 0 {
		t.Fatalf("executed %v, consumed %v: want the tag deferred and the request kept", executedRefs(res), q.consumed)
	}
	slots.free = 1
	res = ask(t, f, q)
	if got := executedRefs(res); !slices.Equal(got, []string{tagRef}) || !slices.Equal(q.consumed, []string{firstID}) {
		t.Errorf("next tick executed %v, consumed %v: want the tag, with the request", got, q.consumed)
	}
	if published[mainRef] != 0 {
		t.Errorf("main published %d times: it had succeeded", published[mainRef])
	}
}

// Neither failed: nothing runs, nothing publishes, and the request is used
// up once.
func TestARetryRequestForACommitThatSucceededEverywhereRunsNothing(t *testing.T) {
	f, q, published := twoRefs(t, map[string]bool{})
	res := ask(t, f, q, firstID)
	if len(res.Executed) != 0 || len(published) != 0 {
		t.Errorf("executed %v, published %v: want nothing", executedRefs(res), published)
	}
	if !slices.Equal(q.consumed, []string{firstID}) {
		t.Errorf("consumed %v, want the request used up once", q.consumed)
	}
}

// A failed ref whose wait is over is due a retry now, and still takes the
// request: its run is the requested one, recorded as such.
func TestARetryRequestTakesAFailedRefWhoseWaitIsOver(t *testing.T) {
	f, q, _ := twoRefs(t, map[string]bool{tagRef: true})
	later := time.Now().Add(2 * time.Hour)
	f.watcher.Now = func() time.Time { return later }
	res := ask(t, f, q, firstID)
	if got := executedRefs(res); !slices.Equal(got, []string{tagRef}) {
		t.Fatalf("executed %v, want the tag", got)
	}
	runs, err := f.store.List()
	if err != nil {
		t.Fatal(err)
	}
	var requested bool
	for _, r := range runs {
		if r.Ref == tagRef && r.Trigger == run.TriggerRequested && r.Retry != nil && r.Retry.ID == firstID {
			requested = true
		}
	}
	if !requested || !slices.Equal(q.consumed, []string{firstID}) {
		t.Errorf("requested run recorded %v, consumed %v: want the tag's run to be the requested one", requested, q.consumed)
	}
}

// A dry run says what a request would do and uses none up, also a request
// for a commit that succeeded everywhere.
func TestADryRunUsesUpNoRequestForASucceededCommit(t *testing.T) {
	f, q, _ := twoRefs(t, map[string]bool{})
	q.pending = []run.RetryRequest{{ID: firstID, Repository: "klarlabs-studio/kiln", Commit: head(t, f)}}
	if _, err := f.watcher.Once(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if len(q.consumed) != 0 {
		t.Errorf("a dry run used up %v", q.consumed)
	}
}
