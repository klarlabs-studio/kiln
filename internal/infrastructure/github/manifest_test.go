package github

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

// The manifest asks for exactly what kiln uses and nothing more: an App an
// operator registers for their org is a standing grant, so every extra
// permission is one somebody has to justify in an audit.
func TestKilnManifestAsksForExactlyKilnsPermissions(t *testing.T) {
	m := KilnManifest("acme", "", "http://127.0.0.1:5000/callback")

	want := map[string]string{
		"checks":        "write",
		"statuses":      "write",
		"contents":      "write",
		"pull_requests": "write",
		"metadata":      "read",
	}
	if !reflect.DeepEqual(m.DefaultPermissions, want) {
		t.Errorf("permissions %v, want %v", m.DefaultPermissions, want)
	}
	if len(m.DefaultEvents) != 0 {
		t.Errorf("events %v, want none: kiln polls, it never receives a webhook", m.DefaultEvents)
	}
	if m.HookAttributes.Active {
		t.Error("webhook active; kiln has no endpoint to receive it")
	}
	if m.URL != KilnHomepage || m.HookAttributes.URL != KilnHomepage {
		t.Errorf("homepage %q, hook %q, want %q", m.URL, m.HookAttributes.URL, KilnHomepage)
	}
	if m.Public {
		t.Error("public App; it must be installable only on the org that owns it")
	}
	if m.RedirectURL != "http://127.0.0.1:5000/callback" {
		t.Errorf("redirect %q", m.RedirectURL)
	}
	if m.Name != "kiln-acme" {
		t.Errorf("name %q, want kiln-acme", m.Name)
	}
	if !strings.Contains(m.Description, "acme") {
		t.Errorf("description %q does not name the owner", m.Description)
	}
}

// GitHub reads the manifest as JSON, and a field it does not see is a
// default it picks: events must be an empty list, not absent, and the hook
// must say it is inactive.
func TestKilnManifestJSON(t *testing.T) {
	data, err := json.Marshal(KilnManifest("acme", "", "http://127.0.0.1:5000/callback"))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if events, ok := got["default_events"].([]any); !ok || len(events) != 0 {
		t.Errorf("default_events = %v, want []", got["default_events"])
	}
	hook, _ := got["hook_attributes"].(map[string]any)
	if hook["active"] != false || hook["url"] != KilnHomepage {
		t.Errorf("hook_attributes = %v", got["hook_attributes"])
	}
	for _, key := range []string{"name", "url", "description", "redirect_url", "public", "default_permissions"} {
		if _, ok := got[key]; !ok {
			t.Errorf("manifest has no %q", key)
		}
	}
}

func TestKilnManifestName(t *testing.T) {
	tests := []struct {
		name, owner, override, want string
	}{
		{"org", "acme", "", "kiln-acme"},
		{"override wins", "acme", "acme-ci", "acme-ci"},
		{"no owner", "", "", "kiln"},
		{"bounded to GitHub's 34 characters", strings.Repeat("o", 40), "", "kiln-" + strings.Repeat("o", 29)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := KilnManifest(tt.owner, tt.override, "").Name; got != tt.want {
				t.Errorf("name %q, want %q", got, tt.want)
			}
		})
	}
}

func TestManifestFormURL(t *testing.T) {
	tests := []struct {
		name, org, want string
	}{
		{"personal account", "", "https://github.com/settings/apps/new?state=s%2B1"},
		{"organization", "acme", "https://github.com/organizations/acme/settings/apps/new?state=s%2B1"},
		{"organization name is escaped", "a/b", "https://github.com/organizations/a%2Fb/settings/apps/new?state=s%2B1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ManifestFormURL("https://github.com/", tt.org, "s+1"); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
}

// fakePEM is a stand-in key, encoded at run time: its bytes are a marker the
// leak checks look for, not a key.
var fakePEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("kiln-fake-app-key")}))

// fakeKeyBody is the encoded body of fakePEM, which no output may carry.
var fakeKeyBody = strings.Split(fakePEM, "\n")[1]

// fakeConversions serves POST /app-manifests/{code}/conversions as GitHub
// does: unauthenticated, 201 with the App and its one-time secrets.
func fakeConversions(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/app-manifests/c0de/conversions" {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "the code is the credential; no token belongs here", http.StatusBadRequest)
			return
		}
		if status != http.StatusCreated {
			http.Error(w, `{"message":"Not Found","pem":"`+fakePEM+`"}`, status)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":424242,"slug":"kiln-acme","name":"kiln-acme",
			"html_url":"https://github.com/apps/kiln-acme","owner":{"login":"acme"},
			"client_id":"Iv1.x","client_secret":"cs","webhook_secret":null,"pem":%q}`, fakePEM)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestConvertManifest(t *testing.T) {
	srv, _ := fakeConversions(t, http.StatusCreated)

	app, err := ConvertManifest(context.Background(), srv.Client(), srv.URL, "c0de")
	if err != nil {
		t.Fatal(err)
	}
	if app.ID != 424242 || app.Slug != "kiln-acme" || app.Owner.Login != "acme" {
		t.Errorf("app %+v", app)
	}
	if app.PEM != fakePEM {
		t.Error("the private key did not come back")
	}
	if got := app.InstallURL(); got != "https://github.com/apps/kiln-acme/installations/new" {
		t.Errorf("install URL %s", got)
	}
	// The key must never reach a log line through %v or %+v.
	for _, s := range []string{fmt.Sprint(app), fmt.Sprintf("%+v", app), fmt.Sprintf("%#v", app)} {
		if strings.Contains(s, "PRIVATE KEY") || strings.Contains(s, fakeKeyBody) {
			t.Errorf("formatted app carries the key: %s", s)
		}
	}
}

func TestConvertManifestRefusals(t *testing.T) {
	t.Run("GitHub refuses the code", func(t *testing.T) {
		srv, _ := fakeConversions(t, http.StatusNotFound)
		_, err := ConvertManifest(context.Background(), srv.Client(), srv.URL, "c0de")
		if err == nil {
			t.Fatal("a 404 was accepted")
		}
		if strings.Contains(err.Error(), fakeKeyBody) {
			t.Errorf("the error carries the response body: %v", err)
		}
		if !strings.Contains(err.Error(), "404") {
			t.Errorf("the error does not say what GitHub answered: %v", err)
		}
	})

	// The code comes from a browser redirect and goes into a URL path.
	for _, code := range []string{"", "../app/installations", "c0de?x=1", "c0de/x", strings.Repeat("a", 129)} {
		t.Run("malformed code "+url.PathEscape(code), func(t *testing.T) {
			srv, calls := fakeConversions(t, http.StatusCreated)
			if _, err := ConvertManifest(context.Background(), srv.Client(), srv.URL, code); err == nil {
				t.Fatal("a malformed code was accepted")
			}
			if calls.Load() != 0 {
				t.Error("a malformed code reached GitHub")
			}
		})
	}
}
