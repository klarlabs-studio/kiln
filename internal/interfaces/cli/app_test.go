package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testAppPEM is a stand-in key, encoded at run time: its bytes are a marker
// the leak checks look for, not a key.
var testAppPEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("kiln-test-app-key")}))

// fakeAppAPI is GitHub's conversion endpoint for one code.
func fakeAppAPI(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/app-manifests/good-code/conversions" {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":424242,"slug":"kiln-acme","name":"kiln-acme",
			"html_url":"https://github.com/apps/kiln-acme","owner":{"login":"acme"},
			"client_secret":"cs","pem":%q}`, testAppPEM)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

type appRun struct {
	base  string // the local page, e.g. http://127.0.0.1:5123/
	out   *bytes.Buffer
	err   *bytes.Buffer
	done  chan error
	calls *atomic.Int32
}

// startAppFlow runs `kiln app create` against a fake GitHub and returns once
// the local page is listening.
func startAppFlow(t *testing.T, keyFile string) *appRun {
	t.Helper()
	api, calls := fakeAppAPI(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	listening := make(chan string, 1)
	run := &appRun{out: &bytes.Buffer{}, err: &bytes.Buffer{}, done: make(chan error, 1), calls: calls}
	flow := appFlow{
		Org:       "acme",
		KeyFile:   keyFile,
		WebBase:   "https://github.example",
		APIBase:   api.URL,
		HTTP:      api.Client(),
		Listening: func(u string) { listening <- u },
	}
	go func() { run.done <- flow.run(ctx, IO{Out: run.out, Err: run.err}) }()

	select {
	case run.base = <-listening:
	case err := <-run.done:
		t.Fatalf("the flow ended before listening: %v", err)
	case <-ctx.Done():
		t.Fatal("the flow never listened")
	}
	return run
}

func get(t *testing.T, rawURL string) (int, string) {
	t.Helper()
	resp, err := http.Get(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

var (
	formAction    = regexp.MustCompile(`<form[^>]*action="([^"]+)"`)
	manifestInput = regexp.MustCompile(`name="manifest" value="([^"]+)"`)
)

// readPage opens the local page and returns the state it sends to GitHub and
// the manifest it posts.
func readPage(t *testing.T, run *appRun) (string, map[string]any) {
	t.Helper()
	status, page := get(t, run.base)
	if status != http.StatusOK {
		t.Fatalf("page answered %d: %s", status, page)
	}
	action := formAction.FindStringSubmatch(page)
	input := manifestInput.FindStringSubmatch(page)
	if action == nil || input == nil {
		t.Fatalf("page has no manifest form:\n%s", page)
	}
	target, err := url.Parse(html.UnescapeString(action[1]))
	if err != nil {
		t.Fatal(err)
	}
	if got := target.Scheme + "://" + target.Host + target.Path; got != "https://github.example/organizations/acme/settings/apps/new" {
		t.Errorf("form posts to %s", got)
	}
	var manifest map[string]any
	if err := json.Unmarshal([]byte(html.UnescapeString(input[1])), &manifest); err != nil {
		t.Fatalf("manifest is not JSON: %v", err)
	}
	return target.Query().Get("state"), manifest
}

func TestAppCreateRegistersAnAppAndKeepsItsKey(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "kiln-app.pem")
	run := startAppFlow(t, keyFile)

	if u, _ := url.Parse(run.base); u.Hostname() != "127.0.0.1" {
		t.Errorf("listening on %s, want 127.0.0.1 only", u.Host)
	}

	state, manifest := readPage(t, run)
	if len(state) < 32 {
		t.Errorf("state %q is guessable", state)
	}
	if manifest["redirect_url"] != strings.TrimSuffix(run.base, "/")+"/callback" {
		t.Errorf("redirect_url %v, want this listener's callback", manifest["redirect_url"])
	}

	status, body := get(t, run.base+"callback?code=good-code&state="+url.QueryEscape(state))
	if status != http.StatusOK {
		t.Fatalf("callback answered %d: %s", status, body)
	}
	if err := <-run.done; err != nil {
		t.Fatalf("flow: %v", err)
	}

	info, err := os.Stat(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %v, want 0600", info.Mode().Perm())
	}
	if data, _ := os.ReadFile(keyFile); string(data) != testAppPEM {
		t.Error("key file does not hold the App's key")
	}

	out := run.out.String()
	for _, want := range []string{
		"KILN_GITHUB_APP_ID=424242\n",
		"KILN_GITHUB_APP_KEY_FILE=" + keyFile + "\n",
		"https://github.com/apps/kiln-acme/installations/new",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, leaked := range []string{run.out.String(), run.err.String(), body} {
		if strings.Contains(leaked, strings.Split(testAppPEM, "\n")[1]) || strings.Contains(leaked, "PRIVATE KEY") || strings.Contains(leaked, "cs\"") {
			t.Errorf("a secret reached the output:\n%s", leaked)
		}
	}
}

// A redirect that does not carry our state was not started by this page.
// Exchanging its code would register whatever App somebody else chose, under
// this operator's name, so it is refused and the flow keeps waiting.
func TestAppCreateRefusesAForeignState(t *testing.T) {
	run := startAppFlow(t, filepath.Join(t.TempDir(), "kiln-app.pem"))
	state, _ := readPage(t, run)

	for _, bad := range []string{"", "wrong", state + "x", strings.ToUpper(state)} {
		status, _ := get(t, run.base+"callback?code=good-code&state="+url.QueryEscape(bad))
		if status != http.StatusBadRequest {
			t.Errorf("state %q answered %d, want 400", bad, status)
		}
	}
	if n := run.calls.Load(); n != 0 {
		t.Errorf("%d codes were exchanged on a foreign state", n)
	}
	select {
	case err := <-run.done:
		t.Fatalf("a foreign state ended the flow: %v", err)
	default:
	}

	if status, body := get(t, run.base+"callback?code=good-code&state="+url.QueryEscape(state)); status != http.StatusOK {
		t.Fatalf("the real callback answered %d after refusals: %s", status, body)
	}
	if err := <-run.done; err != nil {
		t.Fatal(err)
	}
}

// A page in the operator's browser can make requests to 127.0.0.1 under a
// name it controls (DNS rebinding). Only the listener's own address is served.
func TestAppCreateServesOnlyItsOwnHost(t *testing.T) {
	run := startAppFlow(t, filepath.Join(t.TempDir(), "kiln-app.pem"))

	req, _ := http.NewRequest(http.MethodGet, run.base, nil)
	req.Host = "evil.example:80"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("foreign Host answered %d, want 421", resp.StatusCode)
	}
}

// GitHub shows the key once. A path that cannot take it is refused before
// anything is registered, not after.
func TestAppCreateChecksTheKeyPathFirst(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "taken.pem")
	if err := os.WriteFile(existing, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct{ name, path string }{
		{"existing file", existing},
		{"missing directory", filepath.Join(dir, "nope", "kiln.pem")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listened := false
			flow := appFlow{KeyFile: tt.path, Listening: func(string) { listened = true }}
			if err := flow.run(context.Background(), IO{Out: io.Discard, Err: io.Discard}); err == nil {
				t.Fatal("accepted")
			}
			if listened {
				t.Error("the flow started before the key path was checked")
			}
		})
	}
	if data, _ := os.ReadFile(existing); string(data) != "old" {
		t.Error("an existing file was overwritten")
	}
}

func TestAppCreateUsage(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"no subcommand", []string{"app"}},
		{"unknown subcommand", []string{"app", "delete"}},
		{"no key file", []string{"app", "create", "--org", "acme"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if code := Main(context.Background(), tt.args, IO{Out: &out, Err: &errb}); code != ExitUsage {
				t.Errorf("exit %d, want %d; stderr: %s", code, ExitUsage, errb.String())
			}
		})
	}
}
