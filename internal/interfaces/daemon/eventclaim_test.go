package daemon

import (
	"context"
	"net/http"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

// A token holder asks for a build; it does not get to say what the build
// is. Push and tag authority (secrets, publish, provenance skip) is granted
// only when the clone agrees: the commit is on the branch the push names, or
// is the commit the tag names (audit H3). Otherwise a leaked KILN_TOKEN could
// publish any commit the clone holds, a fork's fetched head included.
func TestRunEventClaims(t *testing.T) {
	tests := []struct {
		name string
		// body builds the request from the repository's commits.
		body func(main, side string) string
		want int
	}{
		{"push on the branch the commit is on",
			func(main, _ string) string { return `{"sha":"` + main + `","event":"push","ref":"refs/heads/main"}` },
			http.StatusOK},
		{"push with no ref is a push on the watched branch",
			func(main, _ string) string { return `{"sha":"` + main + `","event":"push"}` },
			http.StatusOK},
		{"push of a commit the branch does not contain",
			func(_, side string) string { return `{"sha":"` + side + `","event":"push","ref":"refs/heads/main"}` },
			http.StatusForbidden},
		{"push with no ref, of a commit off the watched branch",
			func(_, side string) string { return `{"sha":"` + side + `","event":"push"}` },
			http.StatusForbidden},
		{"push on a branch the clone does not have",
			func(main, _ string) string { return `{"sha":"` + main + `","event":"push","ref":"refs/heads/nope"}` },
			http.StatusForbidden},
		{"push naming a ref that is not a branch",
			func(main, _ string) string { return `{"sha":"` + main + `","event":"push","ref":"refs/tags/v1.0.0"}` },
			http.StatusBadRequest},
		{"tag that names the commit",
			func(main, _ string) string { return `{"sha":"` + main + `","event":"tag","ref":"refs/tags/v1.0.0"}` },
			http.StatusOK},
		{"tag that names another commit",
			func(_, side string) string { return `{"sha":"` + side + `","event":"tag","ref":"refs/tags/v1.0.0"}` },
			http.StatusForbidden},
		{"tag the clone does not have",
			func(main, _ string) string { return `{"sha":"` + main + `","event":"tag","ref":"refs/tags/v9.9.9"}` },
			http.StatusForbidden},
		{"tag with no ref",
			func(main, _ string) string { return `{"sha":"` + main + `","event":"tag"}` },
			http.StatusBadRequest},
		{"pull request is not a claim to check",
			func(_, side string) string { return `{"sha":"` + side + `","event":"pull_request","pr":7}` },
			http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, repo := newServer(t)
			main := repo.Head()
			repo.Tag("v1.0.0")
			// A head that is on no branch of this repository: what a fork's
			// pull request looks like once fetched into the clone.
			repo.Git("checkout", "-q", "--detach")
			side := repo.Commit("stranger", "evil.txt", "x\n")
			repo.Git("update-ref", "refs/kiln/pull/7", side)
			repo.Git("checkout", "-q", "main")

			published := false
			srv.Deps.Engine.Publisher = ports.PublishFunc(func(context.Context, ports.PublishRequest) (ports.PublishResult, error) {
				published = true
				return ports.PublishResult{Digest: "sha256:abc", Signed: true}, nil
			})

			rec := do(t, srv, http.MethodPost, "/v1/run", []byte(tt.body(main, side)), bearer())
			if rec.Code != tt.want {
				t.Fatalf("code = %d, want %d; body = %s", rec.Code, tt.want, rec.Body.String())
			}
			if tt.want != http.StatusOK && published {
				t.Error("a refused claim published")
			}
		})
	}
}
