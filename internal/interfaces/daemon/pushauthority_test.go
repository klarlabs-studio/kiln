package daemon

import (
	"context"
	"net/http"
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
