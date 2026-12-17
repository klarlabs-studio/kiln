package watch

import (
	"context"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcli"
)

// rewriter is the box's git with an untrusted run at work beside it: after
// every fetch, before discovery reads anything, after rewrites refs in the
// shared clone, as a pull request's gate in a worktree of it can (#220).
type rewriter struct {
	ports.Git
	after func()
}

func (r rewriter) Fetch(ctx context.Context, dir, remote string, refspecs ...string) error {
	err := r.Git.Fetch(ctx, dir, remote, refspecs...)
	r.after()
	return err
}

// #220: discovery decides what is a push of the watched branch, a tag, and
// which commit a pull request is. Read from the clone, a planted commit became
// a trusted push or tag run, or a same-repository pull request's job. Every
// job's commit now comes from the remote.
func TestDiscoveryTakesEveryCommitFromTheRemote(t *testing.T) {
	f := newFixture(t)
	f.watcher.Pipeline.Watch.Forks = config.ForksAll
	f.upstream.Tag("v1.0.0")
	if _, err := f.watcher.Once(t.Context(), false); err != nil {
		t.Fatal(err)
	}

	tip := f.upstream.Commit("second", "app.txt", "two\n")
	pr := f.upstream.Commit("pull request work", "pr.txt", "x\n")
	f.upstream.Git("update-ref", "refs/pull/9/head", pr)
	f.upstream.Git("reset", "-q", "--hard", tip)
	f.upstream.Tag("v2.0.0")

	planted := strings.TrimSpace(f.local.Git("commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "planted by a gate"))
	f.watcher.Git = rewriter{Git: f.watcher.Git, after: func() {
		f.local.Git("update-ref", "refs/remotes/origin/main", planted)
		f.local.Git("tag", "-f", "v2.0.0", planted)
		f.local.Git("tag", "-f", "v3.0.0", planted)
		f.local.Git("update-ref", gitcli.PullRefNamespace+"9", planted)
	}}

	res, err := f.watcher.Once(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"refs/heads/main": tip, "refs/tags/v2.0.0": tip, "refs/pull/9/head": pr}
	seen := map[string]string{}
	for _, j := range res.Discovered {
		if j.SHA == planted {
			t.Errorf("discovered the planted commit as %s (%s)", j.Ref, j.Event)
		}
		seen[j.Ref] = j.SHA
	}
	for ref, sha := range want {
		if seen[ref] != sha {
			t.Errorf("%s discovered at %q, want the remote's %s", ref, seen[ref], sha)
		}
	}
	if _, ok := seen["refs/tags/v3.0.0"]; ok {
		t.Error("a tag only the clone has was discovered")
	}
}

// Re-review of #235, should-fix 4: a tick asked the remote three times in a
// row (branch, tags, pull requests) while holding the repository lock, up to
// a timeout each. It asks once, for refs/pull/*/head only.
func TestATickAsksTheRemoteOnce(t *testing.T) {
	f := newFixture(t)
	f.watcher.Pipeline.Watch.Forks = config.ForksAll
	f.upstream.Tag("v1.0.0")
	pr := f.upstream.Commit("pull request work", "pr.txt", "x\n")
	f.upstream.Git("update-ref", "refs/pull/9/head", pr)
	f.upstream.Git("update-ref", "refs/pull/9/merge", pr)
	f.upstream.Git("reset", "-q", "--hard", "HEAD~1")

	recorder := execx.NewFake()
	recorder.On("git", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.NewSystem().Run(t.Context(), c)
	}})
	g := f.watcher.Git.(*gitcli.Git)
	g.Remote.Runner = recorder

	for range 2 {
		before := len(recorder.Lines())
		if _, err := f.watcher.Once(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		var asks []string
		for _, line := range recorder.Lines()[before:] {
			if strings.Contains(line, "ls-remote") {
				asks = append(asks, line)
			}
		}
		if len(asks) != 1 {
			t.Fatalf("the tick asked the remote %d times:\n%s", len(asks), strings.Join(asks, "\n"))
		}
		if strings.Contains(asks[0], "refs/pull/* ") || strings.HasSuffix(asks[0], "refs/pull/*") {
			t.Errorf("asked for every pull ref, not only the heads: %s", asks[0])
		}
	}
}
