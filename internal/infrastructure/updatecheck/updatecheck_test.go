package updatecheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const latestRelease = `{"tag_name":"v1.5.0","body":"untrusted release notes","assets":[{"url":"/asset"}]}`

func TestReleaseCheckUsesOneAnonymousRequestAndReusesItsAnswer(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "unused-token")
	t.Setenv("GH_TOKEN", "unused-token")
	var calls atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/repos/klarlabs-studio/kiln/releases/latest" || r.ContentLength != 0 {
			t.Errorf("unexpected request: %s %s (%d bytes)", r.Method, r.URL, r.ContentLength)
		}
		if len(r.Header) != 3 || r.UserAgent() != "release-check" || r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("Connection") != "close" {
			t.Errorf("unexpected request headers: %v", r.Header)
		}
		_, _ = io.WriteString(w, latestRelease)
	})
	base := t.TempDir()

	if got := check(t.Context(), "v1.4.2", base, client); got != (Result{Available, "1.4.2", "1.5.0"}) {
		t.Fatalf("new release = %+v", got)
	}
	if got := check(t.Context(), "1.5.0+build.2", base, client); got.Status != UpToDate {
		t.Errorf("installed release = %+v", got)
	}
	if got := check(t.Context(), "1.10.0", base, client); got.Status != UpToDate {
		t.Errorf("newer installed release = %+v", got)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
	info, err := os.Stat(filepath.Join(base, cacheDir, cacheFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("cache mode = %#o, want 0600", got)
	}
}

func TestReleaseCheckIgnoresBuildsWithoutAStableVersion(t *testing.T) {
	base := t.TempDir()
	client := testClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("an incomparable build asked for a release")
	})
	for _, build := range []string{"dev", "(devel)", "1.5.0-rc.2", "v1.4.2-3-gabcdef0", "v1.4.2-dirty", "v1.4.2+dirty", "v0.0.0-20260101120000-abcdef012345"} {
		if got := check(t.Context(), build, base, client); got.Status != NotChecked {
			t.Errorf("%q: %+v", build, got)
		}
	}
	if _, err := os.Stat(filepath.Join(base, cacheDir)); !os.IsNotExist(err) {
		t.Errorf("incomparable build created a cache: %v", err)
	}
}

func TestReleaseCheckFailuresStayQuietAndCountTowardTheDailyLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{"bad status", http.StatusServiceUnavailable, latestRelease},
		{"malformed JSON", http.StatusOK, latestRelease + `{}`},
		{"oversized", http.StatusOK, latestRelease + strings.Repeat(" ", responseLimit)},
		{"control characters", http.StatusOK, `{"tag_name":"v1.5.0\nnew line"}`},
		{"tag ref", http.StatusOK, `{"tag_name":"refs/tags/v1.5.0"}`},
		{"double prefix", http.StatusOK, `{"tag_name":"vv1.5.0"}`},
		{"prerelease tag", http.StatusOK, `{"tag_name":"v1.5.0-rc.1"}`},
		{"marked prerelease", http.StatusOK, `{"tag_name":"v1.5.0","prerelease":true}`},
		{"draft", http.StatusOK, `{"tag_name":"v1.5.0","draft":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			})
			base := t.TempDir()
			for range 2 {
				if got := check(t.Context(), "1.4.2", base, client); got != (Result{Status: NotChecked}) {
					t.Errorf("failed release check = %+v", got)
				}
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("failed requests = %d, want 1", got)
			}
		})
	}
}

func TestReleaseCheckDoesNotFollowRedirects(t *testing.T) {
	var calls atomic.Int32
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	})
	if got := check(t.Context(), "1.4.2", t.TempDir(), client); got.Status != NotChecked || calls.Load() != 1 {
		t.Errorf("redirect: result = %+v, requests = %d", got, calls.Load())
	}
}

func TestReleaseCheckTimesOutWhileReading(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"tag_name":`)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		<-r.Context().Done()
	})
	base := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), requestLimit+2*time.Second)
	defer cancel()
	start := time.Now()
	if got := check(ctx, "1.4.2", base, client); got.Status != NotChecked {
		t.Errorf("slow release check = %+v", got)
	}
	if took := time.Since(start); took > requestLimit+time.Second {
		t.Errorf("release check took %v, want about %v", took, requestLimit)
	}
}

func TestReleaseCheckSkipsConcurrentRequests(t *testing.T) {
	var calls atomic.Int32
	arrived, finish := make(chan struct{}), make(chan struct{})
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(arrived)
			select {
			case <-finish:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, latestRelease)
	})
	base := t.TempDir()
	first := make(chan Result, 1)
	go func() { first <- check(t.Context(), "1.4.2", base, client) }()
	select {
	case <-arrived:
	case got := <-first:
		t.Fatalf("first check ended before making a request: %+v", got)
	}
	second := check(t.Context(), "1.4.2", base, client)
	close(finish)
	if got := <-first; got.Status != Available || second.Status != NotChecked || calls.Load() != 1 {
		t.Errorf("first = %+v, second = %+v, requests = %d", got, second, calls.Load())
	}
}

func TestReleaseCheckRefreshesUnusableCache(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"broken", "{"},
		{"future", cachedRelease(t, time.Now().Add(time.Hour), "9.9.9")},
		{"expired", cachedRelease(t, time.Now().Add(-25*time.Hour), "9.9.9")},
		{"bad version", cachedRelease(t, time.Now(), "9.9.9\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, latestRelease)
			})
			base := t.TempDir()
			path := filepath.Join(base, cacheDir, cacheFile)
			writeLocal(t, path, tc.content)
			if got := check(t.Context(), "1.4.2", base, client); got.Latest != "1.5.0" {
				t.Errorf("check with unusable cache = %+v", got)
			}
		})
	}
}

func TestReleaseCacheCannotFollowLinksOutOfItsDirectory(t *testing.T) {
	for _, link := range []func(string, string) error{
		func(target, file string) error { return os.Symlink(filepath.Join("..", filepath.Base(target)), file) },
		os.Link,
	} {
		base := t.TempDir()
		path := filepath.Join(base, cacheDir, cacheFile)
		outside := filepath.Join(filepath.Dir(filepath.Dir(path)), "outside.json")
		content := cachedRelease(t, time.Now(), "9.9.9")
		writeLocal(t, outside, content)
		if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := link(outside, path); err != nil {
			t.Fatal(err)
		}
		client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, latestRelease)
		})
		if got := check(t.Context(), "1.4.2", base, client); got.Latest != "1.5.0" {
			t.Errorf("linked cache result = %+v", got)
		}
		if got, err := os.ReadFile(outside); err != nil || string(got) != content {
			t.Errorf("outside cache changed: %q, %v", got, err)
		}
	}
}

func TestReleaseCheckSettings(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	for _, key := range []string{
		EnvName, "CI", "CONTINUOUS_INTEGRATION", "GITHUB_ACTIONS", "GITLAB_CI", "TF_BUILD",
		"JENKINS_URL", "TEAMCITY_VERSION", "BUILDKITE", "CIRCLECI", "TRAVIS", "DRONE", "APPVEYOR",
	} {
		t.Setenv(key, "")
	}
	if !enabled() {
		t.Error("check is off by default")
	}
	for _, key := range []string{EnvName, "CI", "GITHUB_ACTIONS", "TF_BUILD"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "0")
			if enabled() {
				t.Error("check is on despite the environment")
			}
		})
	}
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, "kiln", "config.yaml")
	for _, on := range []bool{false, true} {
		writeLocal(t, config, fmt.Sprintf("update_check: %t\n", on))
		if got := enabled(); got != on {
			t.Errorf("check enabled = %t with update_check: %t", got, on)
		}
	}
}

func writeLocal(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func cachedRelease(t *testing.T, at time.Time, latest string) string {
	t.Helper()
	data, err := json.Marshal(entry{Attempted: at, Latest: latest})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Use a local HTTP server over in-memory connections so the tests can also
// run in sandboxes that forbid listening on a loopback port.
func testClient(t *testing.T, handler http.HandlerFunc) *http.Client {
	t.Helper()
	l := &pipeListener{incoming: make(chan net.Conn), closed: make(chan struct{})}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	client := newClient()
	// A proxy of the machine would take the request past the local server.
	client.Transport.(*http.Transport).Proxy = nil
	client.Transport.(*http.Transport).DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" || addr != "api.github.com:443" {
			t.Errorf("unexpected connection to %s %s", network, addr)
			return nil, net.ErrClosed
		}
		local, server := net.Pipe()
		select {
		case l.incoming <- server:
			return local, nil
		case <-ctx.Done():
			_ = server.Close()
			_ = local.Close()
			return nil, ctx.Err()
		}
	}
	return client
}

type pipeListener struct {
	incoming chan net.Conn
	closed   chan struct{}
	once     sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.incoming:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func TestReleaseCheckUsesTheConfiguredProxy(t *testing.T) {
	transport, ok := newClient().Transport.(*http.Transport)
	if !ok || transport.Proxy == nil {
		t.Fatal("the update check ignores HTTPS_PROXY and NO_PROXY")
	}
}
