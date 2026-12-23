package poll

import (
	"context"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/application/watch"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcli"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

// testRemoteTimeout bounds one ask of the test's local remote.
const testRemoteTimeout = 5 * time.Minute

func newWatcher(t *testing.T) (*watch.Watcher, *gittest.Repo) {
	t.Helper()
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	local := upstream.Clone(t)

	s := store.NewMemory()
	return &watch.Watcher{
		Engine: engine.New(engine.Engine{
			Prover: ports.ProveFunc(func(context.Context, ports.ProveRequest) error { return nil }),
			Publisher: ports.PublishFunc(func(context.Context, ports.PublishRequest) (ports.PublishResult, error) {
				return ports.PublishResult{}, nil
			}),
			Store: s,
			Log:   obs.Discard(),
		}),
		Store: s,
		// The remote pinned as boot pins it (#220).
		Git: &gitcli.Git{Runner: execx.NewSystem(), Remote: remoteref.Remote{
			Name: "origin", URL: upstream.Dir, Runner: execx.NewSystem(),
			// A test machine under load answers a local ls-remote far
			// slower than production's deadline assumes (59 s seen in a
			// gate): the tests give it their own, production keeps its.
			Timeout: testRemoteTimeout,
		}},
		Log:           obs.Discard(),
		Dir:           local.Dir,
		Pipeline:      config.Default(),
		FetchAttempts: 1,
	}, upstream
}

func TestPollSeesOnlyTheTrackedBranch(t *testing.T) {
	w, upstream := newWatcher(t)
	upstream.Tag("v1.0.0")
	prSHA := upstream.Commit("pr", "f.txt", "x\n")
	upstream.Git("update-ref", "refs/pull/7/head", prSHA)
	upstream.Git("reset", "--hard", "HEAD~1")

	res, err := New(w).Once(t.Context(), true)
	if err != nil {
		t.Fatalf("Once: %v", err)
	}

	if len(res.Discovered) != 1 {
		t.Fatalf("discovered %+v, want only the branch", res.Discovered)
	}
	if res.Discovered[0].Ref != "refs/heads/main" {
		t.Errorf("Ref = %q", res.Discovered[0].Ref)
	}
}

func TestPollForcesBranchOnlyAndDropsTheAPIClient(t *testing.T) {
	w, _ := newWatcher(t)
	w.BranchesOnly = false
	w.Forge = github.NewClient("tok", github.Repo{Owner: "o", Name: "r"}, obs.Discard())

	got := New(w).Watcher()

	if !got.BranchesOnly {
		t.Error("a poller that can be configured to read pull requests is not a poller")
	}
	if got.Forge != nil {
		t.Error("poll has no pull request jobs for an API answer to apply to")
	}
}

func TestNewDoesNotMutateTheOriginalWatcher(t *testing.T) {
	w, _ := newWatcher(t)
	client := github.NewClient("tok", github.Repo{Owner: "o", Name: "r"}, obs.Discard())
	w.Forge = client

	_ = New(w)

	if w.BranchesOnly {
		t.Error("New mutated the caller's watcher")
	}
	if w.Forge != client {
		t.Error("New stripped the caller's API client")
	}
}
