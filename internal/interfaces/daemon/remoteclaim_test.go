package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// #220: a pull request's gate runs in a worktree of the box's clone and can
// write its .git. It rewrites refs/remotes/origin/main, the local main and the
// tags to a commit of its own, then a privileged POST /v1/run claims that
// commit as a push or a tag. The claim is checked against what the remote
// says now, never against refs in the shared clone.
func TestAClaimIsCheckedAgainstTheRemote(t *testing.T) {
	upstream := gittest.New(t)
	tip := upstream.Commit("first", "app.txt", "one\n")
	upstream.Tag("v1.0.0")
	box := upstream.Clone(t)
	box.Git("fetch", "-q", "origin", "+refs/tags/*:refs/tags/*")
	srv := newServerAt(t, box)

	planted := box.Commit("planted by a pull request's gate", "app.txt", "two\n")
	box.Git("update-ref", "refs/remotes/origin/main", planted)
	box.Git("update-ref", "refs/heads/main", planted)
	box.Git("tag", "-f", "v1.0.0", planted)
	box.Git("tag", "v9.9.9", planted)

	for name, tc := range map[string]struct {
		body string
		want int
	}{
		"the planted commit as a push":           {`{"sha":"` + planted + `","event":"push","ref":"refs/heads/main"}`, http.StatusForbidden},
		"the planted commit as the watched push": {`{"sha":"` + planted + `","event":"push"}`, http.StatusForbidden},
		"the planted commit under a moved tag":   {`{"sha":"` + planted + `","event":"tag","ref":"refs/tags/v1.0.0"}`, http.StatusForbidden},
		"the planted commit under a new tag":     {`{"sha":"` + planted + `","event":"tag","ref":"refs/tags/v9.9.9"}`, http.StatusForbidden},
		"the remote's tip as a push":             {`{"sha":"` + tip + `","event":"push","ref":"refs/heads/main"}`, http.StatusOK},
		"the remote's tag":                       {`{"sha":"` + tip + `","event":"tag","ref":"refs/tags/v1.0.0"}`, http.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			rec := do(t, srv, http.MethodPost, "/v1/run", []byte(tc.body), bearer())
			if rec.Code != tc.want {
				t.Errorf("code = %d, want %d; body = %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	// The clone's URL is not asked: it was pinned at boot (#220 review B1).
	box.Git("remote", "set-url", "origin", box.Dir)
	rec := do(t, srv, http.MethodPost, "/v1/run", []byte(`{"sha":"`+planted+`","event":"push","ref":"refs/heads/main"}`), bearer())
	if rec.Code == http.StatusOK {
		t.Errorf("origin pointed at the clone after boot granted the planted push: %s", rec.Body.String())
	}

	// A remote that cannot be asked grants nothing: the clone's refs are not
	// a fallback.
	srv.Deps.Remote.URL = upstream.Dir + "/unreachable"
	rec = do(t, srv, http.MethodPost, "/v1/run", []byte(`{"sha":"`+tip+`","event":"push","ref":"refs/heads/main"}`), bearer())
	if rec.Code == http.StatusOK {
		t.Errorf("an unreachable remote granted a push: %s", rec.Body.String())
	}
}

// retarget is the remote's runner with a gate at work beside it: right after
// the claim's ask, it moves the clone's ref.
type retarget struct {
	execx.Runner
	once sync.Once
	move func()
}

func (r *retarget) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	res, err := r.Runner.Run(ctx, c)
	if slices.Contains(c.Args, "ls-remote") {
		r.once.Do(r.move)
	}
	return res, err
}

// #220 review B2: a claim for a commit-ish ("main") was checked for the
// commit it named then, and the build resolved it again. A gate that moved
// the clone's main in between had its own commit built with push authority.
// The build is the commit the claim was checked for.
func TestARunBuildsTheCommitItsClaimWasCheckedFor(t *testing.T) {
	upstream := gittest.New(t)
	tip := upstream.Commit("first", "app.txt", "one\n")
	box := upstream.Clone(t)
	srv := newServerAt(t, box)
	planted := strings.TrimSpace(box.Git("commit-tree", tip+"^{tree}", "-p", tip, "-m", "planted by a gate"))
	srv.Deps.Remote.Runner = &retarget{Runner: srv.Deps.Remote.Runner, move: func() {
		box.Git("update-ref", "refs/heads/main", planted)
	}}

	rec := do(t, srv, http.MethodPost, "/v1/run", []byte(`{"sha":"main","event":"push","ref":"refs/heads/main"}`), bearer())
	var out struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("code %d: %s", rec.Code, rec.Body.String())
	}
	if out.SHA != tip {
		t.Errorf("built %s, want %s, the commit the claim was checked for (planted: %s)", out.SHA, tip, planted)
	}
}
