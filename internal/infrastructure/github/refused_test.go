package github

import (
	"net/http"
	"testing"
)

// #351: a refused box reads its branch head from the API.
func TestBranchHeadReadsTheRefFromTheAPI(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/klarlabs-studio/kiln/git/ref/heads/release/1.x" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ref":"refs/heads/release/1.x","object":{"type":"commit","sha":"` + sha + `"}}`))
	})
	got, err := client.BranchHead(t.Context(), "release/1.x")
	if err != nil || got != sha {
		t.Errorf("BranchHead = %q, %v; want %s", got, err, sha)
	}
}

func TestBranchHeadRefusesWhatIsNotACommitID(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":{"sha":"--upload-pack=x"}}`))
	})
	if got, err := client.BranchHead(t.Context(), "main"); err == nil {
		t.Errorf("BranchHead = %q, want an error", got)
	}
}
