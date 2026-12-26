package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/domain/isolation"
)

const checkoutHead = "0ld0ld0ld0ld0ld0"

// boxCheckout is the box's checkout as a run reads it: a pipeline that can
// change between watch start and run start, a HEAD, and the watched ref.
type boxCheckout struct {
	mu       sync.Mutex
	pipeline config.Pipeline
	head     string
	source   string
	dirty    bool
	onRef    bool
	onRefErr error
	behind   int
	reads    int
	asked    []string // remote/branch the ref questions named
}

func (b *boxCheckout) Pipeline(context.Context, string) (ports.CheckoutPipeline, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reads++
	return ports.CheckoutPipeline{Pipeline: b.pipeline, Head: b.head, Source: b.source, Dirty: b.dirty}, nil
}

func (b *boxCheckout) OnRef(_ context.Context, _, remote, branch, _ string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked = append(b.asked, remote+"/"+branch)
	return b.onRef, b.onRefErr
}

func (b *boxCheckout) Behind(_ context.Context, _, remote, branch string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked = append(b.asked, remote+"/"+branch)
	return b.behind, nil
}

// logLine is one recorded log call.
type logLine struct {
	level, msg string
	kv         map[string]string
}

// recordingLog keeps every line, bound fields included.
type recordingLog struct {
	mu    *sync.Mutex
	lines *[]logLine
	base  []any
}

func newRecordingLog() recordingLog {
	return recordingLog{mu: &sync.Mutex{}, lines: &[]logLine{}}
}

func (l recordingLog) add(level, msg string, kv []any) {
	all := append(append([]any{}, l.base...), kv...)
	m := map[string]string{}
	for i := 0; i+1 < len(all); i += 2 {
		m[fmt.Sprint(all[i])] = fmt.Sprint(all[i+1])
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	*l.lines = append(*l.lines, logLine{level: level, msg: msg, kv: m})
}

func (l recordingLog) Debug(msg string, kv ...any) { l.add("debug", msg, kv) }
func (l recordingLog) Info(msg string, kv ...any)  { l.add("info", msg, kv) }
func (l recordingLog) Warn(msg string, kv ...any)  { l.add("warn", msg, kv) }
func (l recordingLog) Error(msg string, kv ...any) { l.add("error", msg, kv) }
func (l recordingLog) With(kv ...any) ports.Logger {
	return recordingLog{mu: l.mu, lines: l.lines, base: append(append([]any{}, l.base...), kv...)}
}

func (l recordingLog) find(msg string) []logLine {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logLine
	for _, line := range *l.lines {
		if line.msg == msg {
			out = append(out, line)
		}
	}
	return out
}

// watchedRefHarness is an engine on a box with default pipeline sourcing:
// the checkout's file says main on origin is watched, and its publish
// image is the box's.
func watchedRefHarness(t *testing.T) (*harness, *boxCheckout, *commitPipelines, recordingLog) {
	t.Helper()
	h := newHarness(t)
	box := &boxCheckout{pipeline: commitPipeline(t, image), head: checkoutHead, onRef: true}
	commit := &commitPipelines{pipeline: commitPipeline(t, "ghcr.io/example/from-commit")}
	log := newRecordingLog()
	h.engine.Checkout = box
	h.engine.CommitPipeline = commit
	h.engine.Log = log
	return h, box, commit, log
}

// The source line every run logs, exactly once.
func governed(t *testing.T, log recordingLog) logLine {
	t.Helper()
	lines := log.find("pipeline")
	if len(lines) != 1 {
		t.Fatalf("%d pipeline lines, want exactly one per run", len(lines))
	}
	return lines[0]
}

// A trusted push to the watched ref is governed by that commit's pipeline
// (ADR 0009), without anyone pulling the box's checkout, and the log says
// so by naming the commit.
func TestAPushToTheWatchedRefRunsThatCommitsPipeline(t *testing.T) {
	h, box, commit, log := watchedRefHarness(t)

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if len(commit.asked) != 1 || commit.asked[0] != sha {
		t.Errorf("asked the commits %v for their pipeline, want %s", commit.asked, sha)
	}
	if h.lastPub.Artifact.Image != "ghcr.io/example/from-commit" {
		t.Errorf("published %q, want the commit pipeline's image", h.lastPub.Artifact.Image)
	}
	if line := governed(t, log); line.kv["from"] != "commit "+sha {
		t.Errorf("pipeline from %q, want %q", line.kv["from"], "commit "+sha)
	}
	if len(box.asked) == 0 || box.asked[0] != "origin/main" {
		t.Errorf("asked about %v, want origin/main", box.asked)
	}
}

// The watched ref is the checkout's watch.ref, not main by assumption and
// never the commit's: a commit cannot name its own branch the watched one.
func TestTheWatchedRefComesFromTheCheckout(t *testing.T) {
	h, box, commit, _ := watchedRefHarness(t)
	box.pipeline.Watch.Ref = "trunk"
	box.pipeline.Watch.Remote = "upstream"
	commit.pipeline.Watch.Ref = "main"

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if len(commit.asked) != 0 {
		t.Errorf("a push to a branch the box does not watch supplied its pipeline")
	}
	if h.lastPub.Artifact.Image != image {
		t.Errorf("published %q, want the checkout's %q", h.lastPub.Artifact.Image, image)
	}

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/trunk")); err != nil {
		t.Fatal(err)
	}
	if len(commit.asked) != 1 {
		t.Errorf("a push to the watched trunk did not run its own pipeline")
	}
	if !containsString(box.asked, "upstream/trunk") {
		t.Errorf("asked about %v, want upstream/trunk", box.asked)
	}
}

// Pull requests, same-repo or fork, keep the checkout's pipeline: their
// heads are only being built. So do other branches. A tag keeps it too,
// once its commit's plan agrees (tagplan_test.go, #374).
func TestOnlyAPushToTheWatchedRefRunsItsCommitsPipeline(t *testing.T) {
	cases := []struct {
		name  string
		event isolation.Event
		fork  bool
		ref   string
	}{
		{"same-repo pull request", isolation.EventPullRequest, false, "refs/pull/7/head"},
		{"fork pull request", isolation.EventPullRequest, true, "refs/pull/8/head"},
		{"fork claiming the watched ref", isolation.EventPush, true, "refs/heads/main"},
		{"another branch", isolation.EventPush, false, "refs/heads/feature"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _, commit, log := watchedRefHarness(t)

			_, _ = h.engine.Execute(t.Context(), req(t, tc.event, tc.fork, tc.ref))

			if len(commit.asked) != 0 {
				t.Errorf("the commit was asked for its pipeline: %v", commit.asked)
			}
			if line := governed(t, log); line.kv["from"] != "box checkout at "+checkoutHead {
				t.Errorf("pipeline from %q, want the box checkout at its HEAD", line.kv["from"])
			}
		})
	}
}

// A commit that is not on the watched ref as fetched does not get its own
// pipeline by a caller asserting the ref.
func TestAPushNotOnTheWatchedRefRunsTheCheckoutsPipeline(t *testing.T) {
	for _, tc := range []struct {
		name  string
		onRef bool
		err   error
	}{
		{"not contained", false, nil},
		{"unreadable ref", false, errors.New("no such ref")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, box, commit, log := watchedRefHarness(t)
			box.onRef, box.onRefErr = tc.onRef, tc.err

			if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
				t.Fatal(err)
			}
			if len(commit.asked) != 0 {
				t.Errorf("a commit not on the watched ref supplied its pipeline")
			}
			if h.lastPub.Artifact.Image != image {
				t.Errorf("published %q, want the checkout's", h.lastPub.Artifact.Image)
			}
			if line := governed(t, log); !strings.HasPrefix(line.kv["from"], "box checkout") {
				t.Errorf("pipeline from %q, want the box checkout", line.kv["from"])
			}
		})
	}
}

// A repository that does not version its pipeline leaves the box's file in
// charge; one whose file is broken fails the run rather than build under
// older rules.
func TestTheWatchedRefsMissingOrBrokenPipeline(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		h, _, commit, log := watchedRefHarness(t)
		commit.err = fmt.Errorf("%w at %s:.kiln.yaml", config.ErrNotFound, sha)

		if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
			t.Fatal(err)
		}
		if h.lastPub.Artifact.Image != image {
			t.Errorf("published %q, want the checkout's", h.lastPub.Artifact.Image)
		}
		if line := governed(t, log); line.kv["from"] != "box checkout at "+checkoutHead {
			t.Errorf("pipeline from %q", line.kv["from"])
		}
	})
	t.Run("malformed", func(t *testing.T) {
		h, _, commit, _ := watchedRefHarness(t)
		commit.err = errors.New("apiVersion: unsupported")

		if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err == nil {
			t.Fatal("ran under the checkout's pipeline while the watched ref's was broken")
		}
		if h.proved != 0 {
			t.Errorf("proved %d, want nothing run", h.proved)
		}
	})
}

// The checkout's pipeline is read when the run starts, not when the watch
// process started (#218): a run that waited for a slot builds under the
// file as it is now.
func TestACheckoutChangeBeforeTheRunStartsIsPickedUp(t *testing.T) {
	h, box, _, _ := watchedRefHarness(t)
	atWatchStart := req(t, isolation.EventPullRequest, false, "refs/pull/7/head")
	atWatchStart.Pipeline = commitPipeline(t, "ghcr.io/example/stale")

	box.pipeline = commitPipeline(t, "ghcr.io/example/fresh")
	if _, err := h.engine.Execute(t.Context(), atWatchStart); err != nil {
		t.Fatal(err)
	}
	if box.reads != 1 {
		t.Errorf("read the checkout %d times, want once, at run start", box.reads)
	}

	// The same for a push the box's watched ref governs only through the
	// checkout: here a push to another branch.
	push := req(t, isolation.EventPush, false, "refs/heads/feature")
	push.Pipeline = commitPipeline(t, "ghcr.io/example/stale")
	if _, err := h.engine.Execute(t.Context(), push); err != nil {
		t.Fatal(err)
	}
	if h.lastPub.Artifact.Image != "ghcr.io/example/fresh" {
		t.Errorf("published %q, want the file as it was at run start", h.lastPub.Artifact.Image)
	}
}

// A checkout behind the watched ref is said on every run: its watch
// settings and every other run's pipeline still come from it.
func TestALaggingCheckoutIsReported(t *testing.T) {
	h, box, _, log := watchedRefHarness(t)
	box.behind = 144

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/7/head")); err != nil {
		t.Fatal(err)
	}
	lines := log.find("box checkout is behind the watched ref")
	if len(lines) != 1 || lines[0].level != "warn" {
		t.Fatalf("lag warnings %v, want one warning", lines)
	}
	if lines[0].kv["behind"] != "144" || lines[0].kv["watched"] != "origin/main" {
		t.Errorf("warning fields %v", lines[0].kv)
	}

	box.behind = 0
	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/7/head")); err != nil {
		t.Fatal(err)
	}
	if n := len(log.find("box checkout is behind the watched ref")); n != 1 {
		t.Errorf("%d lag warnings after a current checkout ran, want still 1", n)
	}
}

// KILN_PIPELINE_FROM=operator pins every run to the checkout, as ADR 0005
// had it before ADR 0009.
func TestAPinnedBoxRunsTheCheckoutsPipelineEvenOnTheWatchedRef(t *testing.T) {
	h, _, commit, log := watchedRefHarness(t)
	h.engine.PipelineFrom = PipelineFromCheckout

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if len(commit.asked) != 0 {
		t.Errorf("a pinned box asked the commit for its pipeline")
	}
	if line := governed(t, log); line.kv["from"] != "box checkout at "+checkoutHead {
		t.Errorf("pipeline from %q", line.kv["from"])
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// A commit that governs its run still never says what the box watches:
// its watch.remote would decide where the provenance note is confirmed,
// and its watch.ref what the propose guard protects (review of #219).
func TestACommitsWatchBlockNeverReachesItsRun(t *testing.T) {
	h, _, commit, _ := watchedRefHarness(t)
	p, err := config.Parse(strings.NewReader(`
apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
watch: {remote: nowhere, ref: other}
on:
  push: [prove, publish]
prove: {from: warden}
publish:
  - kind: image
    image: ghcr.io/example/from-commit
    tags: [sha, latest]
tasks:
  announce: {on: [push], run: echo hi}
`))
	if err != nil {
		t.Fatal(err)
	}
	commit.pipeline = p
	notes := &remoteNotes{published: true}
	withNotes(h, notes)
	tasks := &recordingTasks{}
	h.engine.Tasks = tasks
	h.engine.Worktrees = inPlace{}

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPush, false, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	if len(commit.asked) != 1 {
		t.Fatal("the commit's pipeline did not govern the run")
	}
	if notes.remote != "origin" {
		t.Errorf("confirmed the note on %q, want the checkout's origin", notes.remote)
	}
	if len(tasks.runs) != 1 || tasks.runs[0].Watched != "main" {
		t.Errorf("tasks ran with %+v, want one that watches the checkout's main", tasks.runs)
	}
}

// A checkout whose file is malformed when the run starts fails the run:
// there is no older copy that would be right to use instead.
func TestAMalformedCheckoutFileFailsTheRun(t *testing.T) {
	h := newHarness(t)
	h.engine.Checkout = &brokenCheckout{}

	_, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/7/head"))
	if err == nil {
		t.Fatal("ran under a pipeline the checkout no longer holds")
	}
	if h.proved != 0 {
		t.Errorf("proved %d, want nothing run", h.proved)
	}
}

type brokenCheckout struct{ boxCheckout }

var _ ports.BoxCheckout = (*brokenCheckout)(nil)

func (*brokenCheckout) Pipeline(context.Context, string) (ports.CheckoutPipeline, error) {
	return ports.CheckoutPipeline{}, errors.New(".kiln.yaml: apiVersion must be kiln.klarlabs.de/v1")
}

// A checkout file with uncommitted edits is not the file at HEAD, and the
// source line says so.
func TestADirtyCheckoutFileIsNamedSo(t *testing.T) {
	h, box, _, log := watchedRefHarness(t)
	box.dirty = true

	if _, err := h.engine.Execute(t.Context(), req(t, isolation.EventPullRequest, false, "refs/pull/7/head")); err != nil {
		t.Fatal(err)
	}
	if line := governed(t, log); line.kv["from"] != "box checkout at "+checkoutHead+"+dirty" {
		t.Errorf("pipeline from %q, want it marked dirty", line.kv["from"])
	}
}

// Discovery keeps the watch settings loaded at start; the run reads them
// now. When the two disagree, the box says so.
func TestChangedWatchSettingsAreReported(t *testing.T) {
	const msg = "the checkout's watch settings changed since this process started; " +
		"this run uses the current ones, discovery the old ones until kiln restarts"
	h, box, _, log := watchedRefHarness(t)
	r := req(t, isolation.EventPullRequest, false, "refs/pull/7/head")
	r.Pipeline = box.pipeline

	if _, err := h.engine.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if n := len(log.find(msg)); n != 0 {
		t.Fatalf("%d warnings while the settings agree", n)
	}

	box.pipeline.Watch.Ref = "trunk"
	if _, err := h.engine.Execute(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	lines := log.find(msg)
	if len(lines) != 1 || !strings.Contains(lines[0].kv["now"], "ref=trunk") ||
		!strings.Contains(lines[0].kv["at_start"], "ref=main") {
		t.Errorf("warnings %v, want one naming both refs", lines)
	}
}
