package github

import (
	"net/http"
	"strings"
	"testing"
)

// A fork is admitted by a maintainer's approving review of its exact head
// (ADR 0006): the review's commit_id is the commit approved, so a later push
// is new, unapproved code. author_association says whether the reviewer is
// one of the repository's own people; GitHub does not let an author approve
// their own pull request.
func TestForkApproved(t *testing.T) {
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tests := []struct {
		name    string
		reviews string
		want    bool
	}{
		{"maintainer approved this head",
			`[{"state":"APPROVED","commit_id":"` + head + `","author_association":"MEMBER"}]`, true},
		{"owner approved", `[{"state":"APPROVED","commit_id":"` + head + `","author_association":"OWNER"}]`, true},
		{"collaborator approved", `[{"state":"APPROVED","commit_id":"` + head + `","author_association":"COLLABORATOR"}]`, true},
		{"approved an older head",
			`[{"state":"APPROVED","commit_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","author_association":"MEMBER"}]`, false},
		{"an outsider approved",
			`[{"state":"APPROVED","commit_id":"` + head + `","author_association":"CONTRIBUTOR"}]`, false},
		{"a maintainer only commented",
			`[{"state":"COMMENTED","commit_id":"` + head + `","author_association":"MEMBER"}]`, false},
		{"no reviews", `[]`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/klarlabs-studio/kiln/pulls/7/reviews" {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(tt.reviews))
			})
			got, err := c.ForkApproved(t.Context(), 7, head)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("approved = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestForkApprovedReportsAnAPIError(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	})
	if _, err := c.ForkApproved(t.Context(), 7, strings.Repeat("a", 40)); err == nil {
		t.Error("an API refusal read as an answer")
	}
}
