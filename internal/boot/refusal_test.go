package boot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/refusal"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

const (
	refusedMain = "1111111111111111111111111111111111111111"
	refusedPull = "2222222222222222222222222222222222222222"
)

// fakeRefusalAPI is GitHub for a refused box of acme/app: main's head, one
// open pull request whose own config names another check's context, main
// turning warden's status on, and every write recorded.
func fakeRefusalAPI(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var writes []string
	wardenOn := base64.StdEncoding.EncodeToString([]byte("status:\n  enabled: true\n"))
	pullOwn := base64.StdEncoding.EncodeToString([]byte("status:\n  enabled: true\n  context: ci / Test\n"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const repo = "/repos/acme/app"
		if r.Method != http.MethodGet {
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Name, State, Context string
				HeadSHA              string `json:"head_sha"`
			}
			_ = json.Unmarshal(body, &payload)
			mu.Lock()
			writes = append(writes, r.Method+" "+strings.TrimPrefix(r.URL.Path, repo)+" "+payload.Name+payload.State+" "+payload.Context+" "+payload.HeadSHA)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":7}`))
			return
		}
		switch path := r.URL.Path; {
		case path == repo:
			_, _ = w.Write([]byte(`{"full_name":"acme/app"}`))
		case path == repo+"/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"` + refusedMain + `"}}`))
		case path == repo+"/pulls":
			_, _ = w.Write([]byte(`[{"number":1,"head":{"sha":"` + refusedPull + `","repo":{"full_name":"acme/app"}},"base":{"repo":{"full_name":"acme/app"}}}]`))
		case path == repo+"/contents/.warden.yaml" && r.URL.Query().Get("ref") == "main":
			_, _ = w.Write([]byte(`{"type":"file","encoding":"base64","content":"` + wardenOn + `"}`))
		case path == repo+"/contents/.warden.yaml" && r.URL.Query().Get("ref") == refusedPull:
			_, _ = w.Write([]byte(`{"type":"file","encoding":"base64","content":"` + pullOwn + `"}`))
		case strings.HasPrefix(path, repo+"/commits/") && strings.HasSuffix(path, "/status"):
			_, _ = w.Write([]byte(`{"total_count":0,"statuses":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(writes)
	}
}

// #351, end to end below the CLI: a box whose boot the tool guard refused
// tells every commit it would have built, through the API alone. Its
// directory is not even a git repository, and a git planted first on PATH
// never runs.
func TestARefusedBootTellsItsCommitsThroughTheAPIAlone(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "git-ran")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o700); err != nil { //nolint:gosec // the test's planted git
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	srv, writes := fakeRefusalAPI(t)
	dir := t.TempDir()
	env := envconfig.Env{Dir: dir, Token: "test-token", Repository: "acme/app", ToolGuardDir: t.TempDir()}
	toTheFake := func(ctx context.Context, env envconfig.Env, dir, remote string, fleet bool, log ports.Logger) (*github.Client, error) {
		c, err := refusalClient(ctx, env, dir, remote, fleet, log)
		if c != nil {
			c.BaseURL = srv.URL
		}
		return c, err
	}
	cause := ports.ErrToolTampered

	if err := reportRefusal(t.Context(), Options{Env: &env}, false, cause, toTheFake); err != nil {
		t.Fatalf("reportRefusal: %v", err)
	}

	got := writes()
	for _, want := range []string{
		"POST /check-runs " + ports.NameProve,
		"POST /statuses/" + refusedMain + " pending warden/gate",
	} {
		if !slices.ContainsFunc(got, func(w string) bool { return strings.HasPrefix(w, want) }) {
			t.Errorf("no %q among the writes %v", want, got)
		}
	}
	// The pull request's own run publishes warden's status on macOS, under
	// main's context, never the one its own config names. On Linux its run
	// is confined in a repository of its own and publishes none, so it gets
	// no pending (#354 review, point 5).
	pullPending := slices.ContainsFunc(got, func(w string) bool {
		return strings.HasPrefix(w, "POST /statuses/"+refusedPull+" pending warden/gate")
	})
	if wantPending := runtime.GOOS != "linux"; pullPending != wantPending {
		t.Errorf("a pending warden status on the pull request: %v, want %v on %s: %v", pullPending, wantPending, runtime.GOOS, got)
	}
	if n := len(slices.DeleteFunc(slices.Clone(got), func(w string) bool { return !strings.HasPrefix(w, "POST /check-runs") })); n != 2 {
		t.Errorf("opened %d prove checks, want one for main and one for the pull request: %v", n, got)
	}
	if slices.ContainsFunc(got, func(w string) bool { return strings.Contains(w, "ci / Test") }) {
		t.Errorf("posted under the context a pull request's own config names: %v", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the refused box ran the git first on PATH")
	}
	rec, ok, err := refusal.Read(recordOf(t, env))
	if err != nil || !ok || rec.Kind != "tools" || !slices.Equal(rec.Checked, []string{refusedMain, refusedPull}) {
		t.Errorf("record %+v (%v, %v), want tools, both commits told", rec, ok, err)
	}

	// The next tick tells nobody again.
	before := len(writes())
	if err := reportRefusal(t.Context(), Options{Env: &env}, false, cause, toTheFake); err != nil {
		t.Fatal(err)
	}
	if after := len(writes()); after != before {
		t.Errorf("the next tick wrote %d more times: %v", after-before, writes()[before:])
	}
}

// Without a token the refusal is recorded, and nothing is told.
func TestARefusedBootWithoutAForgeIsRecorded(t *testing.T) {
	dir := t.TempDir()
	env := envconfig.Env{Dir: dir, Repository: "acme/app", ToolGuardDir: t.TempDir()}
	t.Setenv("HOME", t.TempDir())
	err := reportRefusal(t.Context(), Options{Env: &env}, false, ports.ErrToolTampered,
		func(context.Context, envconfig.Env, string, string, bool, ports.Logger) (*github.Client, error) {
			return nil, errNoForge
		})
	if err == nil {
		t.Error("a box that told nobody reported success")
	}
	if _, ok, rerr := refusal.Read(recordOf(t, env)); rerr != nil || !ok {
		t.Errorf("no record: %v %v", ok, rerr)
	}
}

// What is no guard's refusal reports nothing and records nothing.
func TestABootFailureThatIsNoRefusalReportsNothing(t *testing.T) {
	dir := t.TempDir()
	env := envconfig.Env{Dir: dir, ToolGuardDir: t.TempDir()}
	called := false
	err := reportRefusal(t.Context(), Options{Env: &env}, false, os.ErrPermission,
		func(context.Context, envconfig.Env, string, string, bool, ports.Logger) (*github.Client, error) {
			called = true
			return nil, nil
		})
	if err != nil || called {
		t.Errorf("reportRefusal = %v, client built %v; want nothing done", err, called)
	}
	if _, ok, _ := refusal.Read(recordOf(t, env)); ok {
		t.Error("recorded a refusal for an error that is none")
	}
}

// recordOf is the refusal record of the box env names.
func recordOf(t *testing.T, env envconfig.Env) string {
	t.Helper()
	path, err := refusal.PathFor(env.ToolGuardDir, env.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// #354 review, point 1: a head the box already built keeps its green
// check; a refused boot tells only the commits that wait on it.
func TestARefusedBootLeavesABuiltHeadAlone(t *testing.T) {
	srv, writes := fakeRefusalAPI(t)
	dir := t.TempDir()
	env := envconfig.Env{Dir: dir, Token: "test-token", Repository: "acme/app", ToolGuardDir: t.TempDir()}
	if err := store.NewFile(resolveDB("", dir)).Save(&run.Run{
		ID: "built", SHA: refusedMain, Ref: "refs/heads/main", Phase: run.PhaseSucceeded, StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	toTheFake := func(ctx context.Context, env envconfig.Env, dir, remote string, fleet bool, log ports.Logger) (*github.Client, error) {
		c, err := refusalClient(ctx, env, dir, remote, fleet, log)
		if c != nil {
			c.BaseURL = srv.URL
		}
		return c, err
	}
	if err := reportRefusal(t.Context(), Options{Env: &env}, false, ports.ErrToolTampered, toTheFake); err != nil {
		t.Fatal(err)
	}
	for _, w := range writes() {
		if strings.Contains(w, refusedMain) {
			t.Errorf("told the head the box already built: %s", w)
		}
	}
	if !slices.ContainsFunc(writes(), func(w string) bool { return strings.Contains(w, refusedPull) }) {
		t.Errorf("did not tell the pull request that waits on the box: %v", writes())
	}
}

// #354 review, point 7: a box without a forge records its refusal and
// tells nobody, so no commit is recorded as told before it has a token.
func TestABoxWithoutAForgeGetsNoReporterForItsRefusals(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	deps := build(t, repo.Dir, env(t))
	n, ok := deps.Engine.Refusals.(*refusal.Notice)
	if !ok {
		t.Fatalf("Refusals = %T, want the refusal notice", deps.Engine.Refusals)
	}
	if n.Checks != nil || n.Forge != nil {
		t.Errorf("a box without a forge tells with %T and %T", n.Checks, n.Forge)
	}
}
