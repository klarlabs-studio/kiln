package github

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// installationFake is GitHub as #170 met it: an installation that grants
// some permissions, which refuses (422) a token request for more than it
// grants, the way api.github.com does.
type installationFake struct {
	mu        sync.Mutex
	granted   map[string]string
	requested []map[string]string
	lookups   int
	calls     []string
	expiresIn time.Duration
}

func newInstallationFake(t *testing.T, granted map[string]string) (*installationFake, *httptest.Server) {
	t.Helper()
	f := &installationFake{granted: granted, expiresIn: time.Hour}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *installationFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/app/installations/42":
		f.lookups++
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "permissions": f.granted})
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
		var body struct {
			Permissions map[string]string `json:"permissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.requested = append(f.requested, body.Permissions)
		for perm, level := range body.Permissions {
			if rank(level) > rank(f.granted[perm]) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"The permissions requested are not granted to this installation."}`))
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token": "ghs_scoped", "expires_at": time.Now().Add(f.expiresIn).UTC().Format(time.RFC3339),
		})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/klarlabs-studio/kiln/pulls/7":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"number": 7, "head": map[string]any{"sha": "abc", "ref": "f", "repo": map[string]any{"full_name": "klarlabs-studio/kiln"}},
			"base": map[string]any{"repo": map[string]any{"full_name": "klarlabs-studio/kiln"}},
		})
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func rank(level string) int {
	switch level {
	case "read":
		return 1
	case "write":
		return 2
	case "admin":
		return 3
	}
	return 0
}

// The installation of #170: pull requests read, the rest of kiln's set.
var readOnlyPulls = map[string]string{
	"checks": "write", "statuses": "write", "contents": "write",
	"pull_requests": "read", "metadata": "read",
}

func appClient(t *testing.T, srv *httptest.Server) (*AppTokens, *Client) {
	t.Helper()
	app := &AppTokens{AppID: "1234", InstallationID: "42", Key: testKey(t), BaseURL: srv.URL,
		Repo: Repo{Owner: "klarlabs-studio", Name: "kiln"}}
	c := NewClient("", app.Repo, nil)
	c.BaseURL, c.Tokens, c.Attempts = srv.URL, app, 1
	return app, c
}

// #170: v0.14.0 asked for pull_requests: write on every mint, the
// installation granted read, and GitHub refused every token. A box lost
// checks, statuses and fork status at once.
func TestAMintAsksOnlyForWhatTheInstallationGrants(t *testing.T) {
	f, srv := newInstallationFake(t, readOnlyPulls)
	app, _ := appClient(t, srv)
	if _, err := app.Token(t.Context()); err != nil {
		t.Fatalf("Token: %v", err)
	}
	got := f.requested[0]
	if got["pull_requests"] != "read" || got["checks"] != "write" || got["contents"] != "write" {
		t.Errorf("requested %v, want kiln's set capped at the installation's grant", got)
	}
}

// Kiln never asks for more than it uses, whatever the installation grants:
// the intersection, not the grant.
func TestAMintNeverAsksForMoreThanKilnUses(t *testing.T) {
	f, srv := newInstallationFake(t, map[string]string{
		"checks": "write", "statuses": "write", "contents": "admin", "pull_requests": "write",
		"metadata": "read", "administration": "write", "issues": "write",
	})
	app, _ := appClient(t, srv)
	if _, err := app.Token(t.Context()); err != nil {
		t.Fatalf("Token: %v", err)
	}
	got := f.requested[0]
	if got["contents"] != "write" || got["administration"] != "" || got["issues"] != "" || len(got) != 5 {
		t.Errorf("requested %v, want exactly kiln's set", got)
	}
}

// The grant is read once and cached: a renewed token does not ask again.
func TestTheGrantIsCached(t *testing.T) {
	f, srv := newInstallationFake(t, readOnlyPulls)
	f.expiresIn = time.Minute // inside renewBefore: every Token mints
	app, _ := appClient(t, srv)
	for range 3 {
		if _, err := app.Token(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.requested) != 3 || f.lookups != 1 {
		t.Errorf("%d mints, %d grant lookups; want 3 and 1", len(f.requested), f.lookups)
	}
}

// What needs the missing permission fails on its own, naming it; what the
// grant covers goes on working.
func TestAnOperationTheGrantDoesNotCoverFailsNamingThePermission(t *testing.T) {
	f, srv := newInstallationFake(t, readOnlyPulls)
	_, c := appClient(t, srv)

	if _, err := c.LookupPull(t.Context(), 7); err != nil {
		t.Fatalf("reading a pull request with pull_requests: read: %v", err)
	}
	_, _, err := c.OpenPullRequest(t.Context(), "kiln/fix", "main", "t", "b")
	if !errors.Is(err, ErrPermissionMissing) {
		t.Fatalf("OpenPullRequest = %v, want ErrPermissionMissing", err)
	}
	for _, want := range []string{"pull_requests: write", "pull_requests: read", "installation 42", "1234"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %q: %v", want, err)
		}
	}
	for _, call := range f.calls {
		if call == "POST /repos/klarlabs-studio/kiln/pulls" {
			t.Error("asked GitHub to open a pull request the token cannot open")
		}
	}
}

func TestMissingPermissionsListsWhatTheInstallationWithholds(t *testing.T) {
	_, srv := newInstallationFake(t, readOnlyPulls)
	_, c := appClient(t, srv)
	missing, err := c.MissingPermissions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 || missing[0].Permission != "pull_requests" || missing[0].Want != "write" || missing[0].Granted != "read" {
		t.Errorf("MissingPermissions = %+v, want pull_requests write (read granted)", missing)
	}

	_, full := newInstallationFake(t, kilnPermissions())
	_, c = appClient(t, full)
	if missing, err := c.MissingPermissions(t.Context()); err != nil || len(missing) != 0 {
		t.Errorf("a full grant: %+v, %v", missing, err)
	}

	// A personal token has no grant to read: nothing is reported missing.
	if missing, err := NewClient("ghp_x", Repo{Owner: "o", Name: "r"}, nil).MissingPermissions(t.Context()); err != nil || missing != nil {
		t.Errorf("a personal token: %+v, %v", missing, err)
	}
}
