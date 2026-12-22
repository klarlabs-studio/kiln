package github

import (
	"net/http"
	"testing"
)

// #343: the latest state under one context, as branch protection reads it,
// from the commit's combined status. None under the context is not found;
// an answer that is not all of it is an error, never not found.
func TestCommitStatusReadsTheLatestStateUnderTheContext(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for name, c := range map[string]struct {
		body      string
		wantState string
		wantFound bool
		wantErr   bool
	}{
		"success": {`{"state":"success","total_count":2,"statuses":[` +
			`{"context":"ci / Test","state":"failure"},{"context":"warden/gate","state":"success"}]}`, "success", true, false},
		"pending, a partial gate": {`{"state":"pending","total_count":1,"statuses":[` +
			`{"context":"warden/gate","state":"pending"}]}`, "pending", true, false},
		"none under the context": {`{"state":"failure","total_count":1,"statuses":[` +
			`{"context":"ci / Test","state":"failure"}]}`, "", false, false},
		"no statuses at all": {`{"state":"pending","total_count":0,"statuses":[]}`, "", false, false},
		// More statuses than one page holds, and the context not among
		// them: kiln did not see all of it.
		"not all of it": {`{"state":"pending","total_count":101,"statuses":[` +
			`{"context":"ci / Test","state":"success"}]}`, "", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/klarlabs-studio/kiln/commits/"+sha+"/status" ||
					r.URL.Query().Get("per_page") != "100" {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(c.body))
			})
			state, found, err := client.CommitStatus(t.Context(), sha, "warden/gate")
			if (err != nil) != c.wantErr || state != c.wantState || found != c.wantFound {
				t.Errorf("CommitStatus = %q, %v, %v; want %q, %v, error %v", state, found, err, c.wantState, c.wantFound, c.wantErr)
			}
		})
	}
}

func TestCommitStatusReportsAnAPIError(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"Resource not accessible by integration"}`, http.StatusForbidden)
	})
	if state, found, err := client.CommitStatus(t.Context(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "warden/gate"); err == nil || found {
		t.Errorf("CommitStatus = %q, %v, %v; want an error, never not found", state, found, err)
	}
}
