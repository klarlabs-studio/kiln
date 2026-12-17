package daemon

import (
	"net/http"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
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

	// A remote that cannot be asked grants nothing: the clone's refs are not
	// a fallback.
	box.Git("remote", "set-url", "origin", box.Dir+"/unreachable")
	rec := do(t, srv, http.MethodPost, "/v1/run", []byte(`{"sha":"`+planted+`","event":"push","ref":"refs/heads/main"}`), bearer())
	if rec.Code == http.StatusOK {
		t.Errorf("an unreachable remote granted a push: %s", rec.Body.String())
	}
}
