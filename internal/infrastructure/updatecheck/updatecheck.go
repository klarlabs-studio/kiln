// Package updatecheck looks up kiln's latest stable release for interactive commands.
package updatecheck

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	"go.klarlabs.de/kiln/internal/domain/release"
)

const (
	EnvName       = "KILN_UPDATE_CHECK"
	releasesURL   = "https://api.github.com/repos/klarlabs-studio/kiln/releases/latest"
	requestLimit  = 2 * time.Second
	responseLimit = 1 << 20
	localLimit    = 4096

	NotChecked = "not checked"
	UpToDate   = "up to date"
	Available  = "update available"
)

type Result struct {
	Status  string `json:"status"`
	Current string `json:"current,omitempty"`
	Latest  string `json:"latest,omitempty"`
}

// Check uses the user's settings and cache. The caller must be an interactive
// version or doctor command.
func Check(ctx context.Context, build string) Result {
	if enabled() {
		if base, err := os.UserCacheDir(); err == nil {
			return check(ctx, build, base, newClient())
		}
	}
	return Result{Status: NotChecked}
}

func enabled() bool {
	if os.Getenv(EnvName) == "0" {
		return false
	}
	for _, key := range []string{
		"CI", "CONTINUOUS_INTEGRATION", "GITHUB_ACTIONS", "GITLAB_CI", "TF_BUILD",
		"JENKINS_URL", "TEAMCITY_VERSION", "BUILDKITE", "CIRCLECI", "TRAVIS", "DRONE", "APPVEYOR",
	} {
		if os.Getenv(key) != "" {
			return false
		}
	}
	base, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(base) {
		return false
	}
	f, err := os.OpenFile(filepath.Join(base, "kiln", "config.yaml"), os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := readLimited(f, localLimit)
	if err != nil {
		return false
	}
	cfg := struct {
		UpdateCheck bool `yaml:"update_check"`
	}{UpdateCheck: true}
	return yaml.Unmarshal(data, &cfg) == nil && cfg.UpdateCheck
}

func check(ctx context.Context, build, base string, client *http.Client) Result {
	unchecked := Result{Status: NotChecked}
	current, ok := stableVersion(build)
	if !ok || ctx.Err() != nil {
		return unchecked
	}
	cache, err := openCache(base)
	if err != nil {
		return unchecked
	}
	defer func() { _ = cache.Close() }()
	lock, err := lockCache(cache)
	if err != nil {
		return unchecked
	}
	defer func() { _ = lock.Close() }()

	now := time.Now()
	last, ok := loadCache(cache, now)
	if !ok {
		// Record the attempt first, so an error or interrupted check still
		// counts toward the daily limit.
		last = entry{Attempted: now}
		if ctx.Err() != nil || saveCache(cache, last) != nil {
			return unchecked
		}
		last.Latest = fetch(ctx, client)
		if last.Latest != "" && saveCache(cache, last) != nil {
			return unchecked
		}
	}
	latest, ok := stableVersion(last.Latest)
	if !ok {
		return unchecked
	}
	result := Result{
		Status:  UpToDate,
		Current: strings.TrimPrefix(current.String(), "v"),
		Latest:  strings.TrimPrefix(latest.String(), "v"),
	}
	if latest.Compare(current) > 0 {
		result.Status = Available
	}
	return result
}

func newClient() *http.Client {
	return &http.Client{
		Timeout: requestLimit,
		Transport: &http.Transport{
			Proxy:                  http.ProxyFromEnvironment,
			DisableKeepAlives:      true,
			DisableCompression:     true,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func fetch(ctx context.Context, client *http.Client) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "release-check")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	data, err := readLimited(resp.Body, responseLimit)
	if err != nil {
		return ""
	}
	var rel struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if json.Unmarshal(data, &rel) != nil || rel.Draft || rel.Prerelease {
		return ""
	}
	v, ok := stableVersion(rel.Tag)
	if !ok {
		return ""
	}
	return v.String()
}

func stableVersion(tag string) (release.Version, bool) {
	// git describe stamps and Go pseudo-versions can look like prereleases,
	// and Go marks a build from changed files with "+dirty". Compare only
	// stable versions, with the same rules as release tags.
	core, build, _ := strings.Cut(tag, "+")
	if len(tag) > 128 || strings.ContainsAny(core, "/-") || strings.Contains(build, "dirty") {
		return release.Version{}, false
	}
	return release.ParseTag(tag)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("release check: data too large")
	}
	return data, err
}
