package github

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// An installation token is minted for the box's repository and kiln's own
// permissions only (#146). A token for the whole installation would let a
// build script in repository A (goreleaser gets GITHUB_TOKEN) push to
// repository B, and an App granted more than kiln needs would hand that out.
func TestAppTokensAreScopedToTheBoxRepository(t *testing.T) {
	key := testKey(t)
	var body struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/app/installations/42" {
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "permissions": kilnPermissions()})
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "no scope in the mint request: "+err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "ghs_x", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	t.Cleanup(srv.Close)

	src := &AppTokens{AppID: "1234", InstallationID: "42", Key: key, BaseURL: srv.URL,
		Repo: Repo{Owner: "klarlabs-studio", Name: "kiln"}}
	if _, err := src.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(body.Repositories) != 1 || body.Repositories[0] != "kiln" {
		t.Errorf("repositories = %v, want [kiln]", body.Repositories)
	}
	want := map[string]string{"checks": "write", "statuses": "write", "contents": "write",
		"pull_requests": "write", "metadata": "read"}
	for k, v := range body.Permissions {
		if want[k] != v {
			t.Errorf("permission %s: %s requested; kiln uses %q", k, v, want[k])
		}
	}
	if len(body.Permissions) != len(want) {
		t.Errorf("permissions = %v, want exactly %v", body.Permissions, want)
	}
}

// With no repository to scope to, kiln mints nothing rather than a token for
// the whole installation.
func TestAppTokensRefuseToMintWithoutARepository(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1) // would mint, if asked
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_x"})
	}))
	t.Cleanup(srv.Close)
	src := &AppTokens{AppID: "1234", InstallationID: "42", Key: testKey(t), BaseURL: srv.URL}
	if _, err := src.Token(t.Context()); err == nil {
		t.Error("minted an installation-wide token")
	}
	if asked.Load() != 0 {
		t.Error("asked GitHub for a token with no repository to scope it to")
	}
}
