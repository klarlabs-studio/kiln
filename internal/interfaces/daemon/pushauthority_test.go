package daemon

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// Push authority (secrets, publish, moving :latest) belongs to the reviewed
// tip of the watched branch, of the box's own repository (#144).
func TestWebhookPushAuthority(t *testing.T) {
	tests := []struct {
		name, repo, ref string
		build           bool
	}{
		{"a push to the watched branch", "klarlabs-studio/kiln", "refs/heads/main", true},
		{"the repository name in another case", "Klarlabs-Studio/Kiln", "refs/heads/main", true},
		{"a tag", "klarlabs-studio/kiln", "refs/tags/v1.0.0", true},
		{"a push to an unwatched branch", "klarlabs-studio/kiln", "refs/heads/feature", false},
		{"a delivery from another repository", "other/repo", "refs/heads/main", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, repo := newServer(t)
			if tag, ok := strings.CutPrefix(tt.ref, "refs/tags/"); ok {
				// A release is built with its commit's own plan, on main
				// (#374, ADR 0009 amended): main carries one, as a box's
				// repository does.
				repo.Commit("the pipeline", ".kiln.yaml", taggedPlan)
				repo.Tag(tag) // the clone has fetched the tag it is told about
			}
			proved := 0
			srv.Deps.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
				proved++
				return nil
			})
			body := []byte(`{"ref":"` + tt.ref + `","after":"` + repo.Head() + `","repository":{"full_name":"` + tt.repo + `"}}`)
			headers := sign(body)
			headers["X-GitHub-Event"] = "push"

			rec := do(t, srv, http.MethodPost, "/v1/github/webhook", body, headers)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("code = %d, body = %s", rec.Code, rec.Body.String())
			}
			if err := srv.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if built := proved > 0; built != tt.build {
				t.Errorf("built = %v, want %v; body = %s", built, tt.build, rec.Body.String())
			}
		})
	}
}

// A push claim is for the branch's tip. An old commit on main is not a push
// anyone just made: rebuilding it would re-sign it and move :latest back.
func TestRunPushClaimForAnOldAncestorIsRefused(t *testing.T) {
	srv, repo := newServer(t)
	old := repo.Head()
	repo.Commit("second", "app.txt", "two\n")

	rec := do(t, srv, http.MethodPost, "/v1/run",
		[]byte(`{"sha":"`+old+`","event":"push","ref":"refs/heads/main"}`), bearer())
	if rec.Code != http.StatusForbidden {
		t.Errorf("code = %d, want 403; body = %s", rec.Code, rec.Body.String())
	}
}

// A captured old delivery for the watched branch, replayed, names a commit
// that is no longer the tip. Building it would re-sign an old commit and move
// :latest back to it (#144). The webhook's claim is checked like any other.
func TestAReplayedOldPushDeliveryIsIgnored(t *testing.T) {
	srv, repo := newServer(t)
	old := repo.Head()
	repo.Commit("second", "app.txt", "two\n")
	proved := 0
	srv.Deps.Engine.Prover = ports.ProveFunc(func(context.Context, ports.ProveRequest) error {
		proved++
		return nil
	})

	body := []byte(`{"ref":"refs/heads/main","after":"` + old + `","repository":{"full_name":"klarlabs-studio/kiln"}}`)
	headers := sign(body)
	headers["X-GitHub-Event"] = "push"
	rec := do(t, srv, http.MethodPost, "/v1/github/webhook", body, headers)
	if err := srv.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusAccepted || proved != 0 {
		t.Errorf("code %d, built %d times; want 202 ignored and no build: %s", rec.Code, proved, rec.Body.String())
	}
}

// taggedPlan is a repository's committed .kiln.yaml that proves tags.
const taggedPlan = `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
  tag: [prove]
`
