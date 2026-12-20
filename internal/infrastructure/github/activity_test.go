package github

import (
	"net/http"
	"strings"
	"testing"
)

// The push that made a ref name a commit is the forge's own record (#279):
// its before is what that push measured from, which no run on the box can
// write. It is found by its after, on the ref.
func TestPushBeforeIsTheForgesRecordOfThePush(t *testing.T) {
	const (
		after  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		before = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		other  = "cccccccccccccccccccccccccccccccccccccccc"
		zeros  = "0000000000000000000000000000000000000000"
	)
	for name, c := range map[string]struct {
		body   string
		want   string
		wantOK bool
	}{
		"a push": {`[{"before":"` + other + `","after":"` + other + `","ref":"refs/heads/main","activity_type":"push"},` +
			`{"before":"` + before + `","after":"` + after + `","ref":"refs/heads/main","activity_type":"push"}]`, before, true},
		"a force-push":          {`[{"before":"` + other + `","after":"` + after + `","ref":"refs/heads/main","activity_type":"force_push"}]`, other, true},
		"a merged pull request": {`[{"before":"` + before + `","after":"` + after + `","ref":"refs/heads/main","activity_type":"pr_merge"}]`, before, true},
		// A new branch has no before: nothing to measure from but history.
		"a new branch":     {`[{"before":"` + zeros + `","after":"` + after + `","ref":"refs/heads/main","activity_type":"branch_creation"}]`, "", false},
		"another ref":      {`[{"before":"` + before + `","after":"` + after + `","ref":"refs/heads/other","activity_type":"push"}]`, "", false},
		"not pushed (yet)": {`[]`, "", false},
		"not a commit id":  {`[{"before":"main~1","after":"` + after + `","ref":"refs/heads/main","activity_type":"push"}]`, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/klarlabs-studio/kiln/activity" || r.URL.Query().Get("ref") != "refs/heads/main" {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(c.body))
			})
			got, ok, err := client.PushBefore(t.Context(), "refs/heads/main", after)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want || ok != c.wantOK {
				t.Errorf("PushBefore = %q, %v; want %q, %v", got, ok, c.want, c.wantOK)
			}
		})
	}
}

// The forge not answering is an error the caller falls back from, never a
// before.
func TestPushBeforeReportsAnAPIError(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
	})
	if got, ok, err := client.PushBefore(t.Context(), "refs/heads/main", strings.Repeat("a", 40)); err == nil || ok || got != "" {
		t.Errorf("PushBefore = %q, %v, %v; want an error", got, ok, err)
	}
}
