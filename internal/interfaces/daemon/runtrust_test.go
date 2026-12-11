package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// A pull request kilnd cannot look up is a fork. With no number in the body
// and none in the ref there is nothing to ask GitHub, and the permissive
// guess would hand whoever holds the token the box's credentials for a
// stranger's head (audit M7). kiln run and MCP already guess this way.
func TestRunTreatsAPullRequestWithNoNumberAsAFork(t *testing.T) {
	srv, repo := newServer(t)

	rec := do(t, srv, http.MethodPost, "/v1/run",
		[]byte(`{"sha":"`+repo.Head()+`","event":"pull_request"}`), bearer())
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, body = %s", rec.Code, rec.Body.String())
	}
	latest, err := srv.Deps.Store.Latest()
	if err != nil {
		t.Fatal(err)
	}
	if !latest.Fork {
		t.Error("a pull request with no number ran as same-repo")
	}
}

// The ref and the body must agree on which pull request this is.
func TestRunRefusesAPullNumberTheRefContradicts(t *testing.T) {
	srv, repo := newServer(t)

	rec := do(t, srv, http.MethodPost, "/v1/run",
		[]byte(`{"sha":"`+repo.Head()+`","event":"pull_request","ref":"refs/pull/7/head","pr":8}`), bearer())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("code = %d, want 400; body = %s", rec.Code, rec.Body.String())
	}
}

// A synchronous run holds the request open for a whole build. A second
// caller is turned away instead of stacking behind the repository lock, so
// one token cannot pin the box with queued builds (audit L3).
func TestRunRefusesASecondCaller(t *testing.T) {
	srv, repo := newServer(t)
	started := make(chan struct{})
	release := make(chan struct{})
	srv.Deps.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		close(started)
		<-release
		return nil
	})

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- do(t, srv, http.MethodPost, "/v1/run",
			[]byte(`{"sha":"`+repo.Head()+`","event":"push"}`), bearer())
	}()
	<-started

	second := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		second <- do(t, srv, http.MethodPost, "/v1/run",
			[]byte(`{"sha":"`+repo.Head()+`","event":"push"}`), bearer())
	}()
	select {
	case rec := <-second:
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("second caller = %d, want 429; body = %s", rec.Code, rec.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Error("the second caller queued behind the first instead of being turned away")
	}
	close(release)
	if first := <-done; first.Code != http.StatusOK {
		t.Errorf("first caller = %d, body = %s", first.Code, first.Body.String())
	}
}
