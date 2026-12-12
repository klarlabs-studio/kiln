package github

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// grantAllOfKiln is an installation that grants everything kiln's manifest
// asks for. The older fakes answer with it, so their assertions about the mint
// still describe a mint that carries every permission.
var grantAllOfKiln = map[string]string{
	"checks":        "write",
	"statuses":      "write",
	"contents":      "write",
	"pull_requests": "write",
	"metadata":      "read",
}

// githubInstallation is the installation grant a box reported: pull_requests
// read, everything else kiln used at write.
var githubInstallation = map[string]string{
	"checks":        "write",
	"statuses":      "write",
	"contents":      "write",
	"pull_requests": "read",
	"metadata":      "read",
}

// grantedFake answers the installation lookup and the mint call, and records
// what the mint asked for. It refuses, as GitHub does, a token request for a
// permission the installation does not grant (#170).
type grantedFake struct {
	granted  map[string]string
	lookups  atomic.Int32
	request  map[string]string
	mintSeen atomic.Int32
}

func (g *grantedFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app/installations/42":
			g.lookups.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "permissions": g.granted})
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
			g.mintSeen.Add(1)
			var req struct {
				Permissions map[string]string `json:"permissions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			g.request = req.Permissions
			for name, level := range req.Permissions {
				if g.granted[name] != level {
					w.WriteHeader(http.StatusUnprocessableEntity)
					_ = json.NewEncoder(w).Encode(map[string]any{"message": "The level of access for permissions requested are not granted to this installation"})
					return
				}
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token": "ghs_x", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// An installation that grants pull_requests read must still get a token: the
// mint asks for what was granted, not for kiln's full manifest (#170).
func TestAppTokensAskOnlyForTheGrantedPermissions(t *testing.T) {
	fake := &grantedFake{granted: githubInstallation}
	srv := fake.server(t)
	src := &AppTokens{AppID: "1234", InstallationID: "42", Key: testKey(t), BaseURL: srv.URL,
		Repo: Repo{Owner: "klarlabs-studio", Name: "kiln"}}

	token, err := src.Token(t.Context())
	if err != nil {
		t.Fatalf("minting a token against an installation granting pull_requests read: %v", err)
	}
	if token != "ghs_x" {
		t.Fatalf("token = %q, want ghs_x", token)
	}
	// The intersection is what may be asked for: kiln wants pull_requests
	// write, the installation grants read, so the mint asks for neither —
	// asking write is the 422 that lost every box its GitHub (#170).
	if got := fake.request["pull_requests"]; got == "write" {
		t.Errorf("asked for pull_requests write; the installation grants read")
	}
	for name, level := range fake.request {
		if fake.granted[name] != level {
			t.Errorf("asked for %s %q, which the installation does not grant (%q)", name, level, fake.granted[name])
		}
	}
	if _, ok := fake.request["checks"]; !ok {
		t.Errorf("permissions = %v, want the granted ones asked for", fake.request)
	}
}

// The grant is the installation's, so it is read once and kept: one box asked
// GitHub 900 times in a loop and logged every answer.
func TestAppTokensReadTheGrantOnce(t *testing.T) {
	fake := &grantedFake{granted: githubInstallation}
	srv := fake.server(t)
	at := time.Now()
	src := &AppTokens{AppID: "1234", InstallationID: "42", Key: testKey(t), BaseURL: srv.URL,
		Repo: Repo{Owner: "klarlabs-studio", Name: "kiln"},
		now:  func() time.Time { return at }}

	if _, err := src.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Expire the token so the next call mints again.
	at = at.Add(2 * time.Hour)
	if _, err := src.Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := fake.lookups.Load(); got != 1 {
		t.Errorf("installation looked up %d times, want once", got)
	}
	if got := fake.mintSeen.Load(); got != 2 {
		t.Errorf("minted %d times, want twice", got)
	}
}
