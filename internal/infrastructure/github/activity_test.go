package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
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

// activityPages serves the ref's activity as pages of entries, linking each
// to the next by a cursor as GitHub does, and counts the pages asked for.
type activityPages struct {
	pages [][]string // entries per page, as JSON objects
	asked int
	base  string // the server's URL, set once it runs
}

func (a *activityPages) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/repos/klarlabs-studio/kiln/activity" || r.URL.Query().Get("ref") != "refs/heads/main" ||
		r.URL.Query().Get("per_page") != "100" {
		http.NotFound(w, r)
		return
	}
	a.asked++
	page := 0
	if c := r.URL.Query().Get("after"); c != "" {
		page, _ = strconv.Atoi(strings.TrimPrefix(c, "cursor-"))
	}
	if page >= len(a.pages) {
		_, _ = w.Write([]byte(`[]`))
		return
	}
	if page+1 < len(a.pages) {
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/klarlabs-studio/kiln/activity?per_page=100&ref=refs%%2Fheads%%2Fmain&after=cursor-%d>; rel="next"`, a.base, page+1))
	}
	_, _ = w.Write([]byte("[" + strings.Join(a.pages[page], ",") + "]"))
}

func activityEntry(before, after string) string {
	return `{"before":"` + before + `","after":"` + after + `","ref":"refs/heads/main","activity_type":"push"}`
}

func pagedClient(t *testing.T, a *activityPages) *Client {
	t.Helper()
	c := testClient(t, a.serve)
	a.base = c.BaseURL
	return c
}

// A push older than the first 100 entries is found on a later page (#282):
// the Link header's next page is followed.
func TestPushBeforeFollowsTheActivityPages(t *testing.T) {
	after, before := strings.Repeat("a", 40), strings.Repeat("b", 40)
	other := strings.Repeat("c", 40)
	a := &activityPages{pages: [][]string{
		{activityEntry(other, other)},
		{activityEntry(other, other)},
		{activityEntry(before, after)},
	}}
	got, ok, err := pagedClient(t, a).PushBefore(t.Context(), "refs/heads/main", after)
	if err != nil || !ok || got != before {
		t.Fatalf("PushBefore = %q, %v, %v; want %q from the third page", got, ok, err, before)
	}
	if a.asked != 3 {
		t.Errorf("asked for %d pages, want 3", a.asked)
	}
}

// The last page has no next: a push on none of them is not found, and not
// an error.
func TestPushBeforeReadsEveryPageThenSaysNotFound(t *testing.T) {
	other := strings.Repeat("c", 40)
	a := &activityPages{pages: [][]string{{activityEntry(other, other)}, {activityEntry(other, other)}}}
	got, ok, err := pagedClient(t, a).PushBefore(t.Context(), "refs/heads/main", strings.Repeat("a", 40))
	if err != nil || ok || got != "" {
		t.Fatalf("PushBefore = %q, %v, %v; want not found", got, ok, err)
	}
	if a.asked != 2 {
		t.Errorf("asked for %d pages, want 2", a.asked)
	}
}

// Past maxActivityPages kiln stops reading and says so: the push is older
// than the activity it reads, which the caller falls back from to history.
func TestPushBeforeStopsAtTheCap(t *testing.T) {
	other := strings.Repeat("c", 40)
	var pages [][]string
	for range maxActivityPages + 5 {
		pages = append(pages, []string{activityEntry(other, other)})
	}
	a := &activityPages{pages: pages}
	got, ok, err := pagedClient(t, a).PushBefore(t.Context(), "refs/heads/main", strings.Repeat("a", 40))
	if !errors.Is(err, ErrPushBeyondActivity) || ok || got != "" {
		t.Fatalf("PushBefore = %q, %v, %v; want ErrPushBeyondActivity", got, ok, err)
	}
	if a.asked != maxActivityPages {
		t.Errorf("asked for %d pages, want the cap, %d", a.asked, maxActivityPages)
	}
}

// A next link that leaves the API kiln was configured with is never
// followed: the request would carry the token to wherever it points.
func TestPushBeforeNeverFollowsALinkOffTheAPI(t *testing.T) {
	var elsewhere atomic.Int32
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(foreign.Close)
	other := strings.Repeat("c", 40)
	for name, link := range map[string]func(api string) string{
		"another host":    func(string) string { return foreign.URL + "/repos/klarlabs-studio/kiln/activity?after=x" },
		"a relative link": func(string) string { return "/repos/klarlabs-studio/kiln/activity?after=x" },
		"another scheme":  func(string) string { return "ftp://example.invalid/activity" },
		// The API's URL is a prefix of the host's name: not the API.
		"a host extending the API's": func(api string) string { return api + ".evil.invalid/repos/klarlabs-studio/kiln/activity" },
		"credentials in the link": func(api string) string {
			return strings.Replace(api, "://", "://kiln:secret@", 1) + "/repos/klarlabs-studio/kiln/activity"
		},
	} {
		t.Run(name, func(t *testing.T) {
			var api string
			client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Link", "<"+link(api)+`>; rel="next"`)
				_, _ = w.Write([]byte("[" + activityEntry(other, other) + "]"))
			})
			api = client.BaseURL
			_, ok, err := client.PushBefore(t.Context(), "refs/heads/main", strings.Repeat("a", 40))
			// Refused before any request is made: not a failed request to
			// wherever the link pointed.
			if ok || err == nil || !strings.Contains(err.Error(), "not followed") {
				t.Errorf("PushBefore = ok %v, err %v; want the next page refused as not on the API", ok, err)
			}
			if n := elsewhere.Load(); n != 0 {
				t.Fatalf("the foreign server was asked %d time(s)", n)
			}
		})
	}
}

func TestNextLinkIsReadFromTheLinkHeader(t *testing.T) {
	for in, want := range map[string]string{
		`<https://api.github.com/x?after=1>; rel="next", <https://api.github.com/x>; rel="first"`: "https://api.github.com/x?after=1",
		`<https://api.github.com/x>; rel="first", <https://api.github.com/x?after=2>; rel="next"`: "https://api.github.com/x?after=2",
		`<https://api.github.com/x?before=1>; rel="prev"`:                                         "",
		``: "",
		`<https://api.github.com/x?after=3>; rel="next last"`: "https://api.github.com/x?after=3",
	} {
		if got := nextLink(in); got != want {
			t.Errorf("nextLink(%q) = %q, want %q", in, got, want)
		}
	}
}
