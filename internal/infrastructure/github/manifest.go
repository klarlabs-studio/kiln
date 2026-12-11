package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// KilnHomepage is where a registered App points people who wonder what it is.
const KilnHomepage = "https://github.com/klarlabs-studio/kiln"

// DefaultWebURL is GitHub's web root, where an App is registered from a
// manifest. GitHub Enterprise overrides it.
const DefaultWebURL = "https://github.com"

// maxAppName is GitHub's limit on an App's name.
const maxAppName = 34

// AppManifest is a GitHub App registration, posted by the operator's browser
// to GitHub's "new App" page (the App manifest flow).
type AppManifest struct {
	Name               string            `json:"name"`
	URL                string            `json:"url"`
	Description        string            `json:"description"`
	HookAttributes     HookAttributes    `json:"hook_attributes"`
	RedirectURL        string            `json:"redirect_url"`
	Public             bool              `json:"public"`
	DefaultPermissions map[string]string `json:"default_permissions"`
	DefaultEvents      []string          `json:"default_events"`
}

// HookAttributes configures an App's webhook. GitHub requires a URL even for
// an inactive one.
type HookAttributes struct {
	URL    string `json:"url"`
	Active bool   `json:"active"`
}

// KilnManifest is the App a kiln box needs, registered by and for owner (an
// organization or a user; empty when not known).
//
// The permissions are exactly what kiln calls: check runs and commit statuses
// for its gates, contents and pull requests for remediation pull requests, and
// metadata, which every App has. No events: kiln polls, so a webhook would be
// a delivery nobody receives. Private, so only the owner can install it.
func KilnManifest(owner, name, redirectURL string) AppManifest {
	if name == "" {
		name = "kiln"
		if owner != "" {
			name += "-" + owner
		}
	}
	if len(name) > maxAppName {
		name = name[:maxAppName]
	}
	description := "Kiln boxes: posts the checks and commit statuses of kiln's gates and opens its remediation pull requests."
	if owner != "" {
		description = "Kiln boxes for " + owner + ": posts the checks and commit statuses of kiln's gates and opens its remediation pull requests."
	}
	return AppManifest{
		Name:               name,
		URL:                KilnHomepage,
		Description:        description,
		HookAttributes:     HookAttributes{URL: KilnHomepage, Active: false},
		RedirectURL:        redirectURL,
		Public:             false,
		DefaultPermissions: kilnPermissions(),
		DefaultEvents:      []string{},
	}
}

// ManifestFormURL is where the browser posts the manifest: the user's own
// settings, or an organization's when org is set. state comes back on the
// redirect, and is how the receiver knows the redirect is the one it started.
func ManifestFormURL(webBase, org, state string) string {
	base := strings.TrimSuffix(webBase, "/")
	if base == "" {
		base = DefaultWebURL
	}
	path := "/settings/apps/new"
	if org != "" {
		path = "/organizations/" + url.PathEscape(org) + path
	}
	return base + path + "?state=" + url.QueryEscape(state)
}

// CreatedApp is a registered App, with the private key GitHub hands out once.
type CreatedApp struct {
	ID      int64  `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
	Owner   struct {
		Login string `json:"login"`
	} `json:"owner"`
	// PEM is the App's private key. It is written to a file and nowhere else;
	// String and GoString leave it out.
	PEM string `json:"pem"`
}

// InstallURL is where the owner chooses the repositories the App can see.
func (a CreatedApp) InstallURL() string {
	return strings.TrimSuffix(a.HTMLURL, "/") + "/installations/new"
}

// String describes the App without its key.
func (a CreatedApp) String() string {
	return fmt.Sprintf("App %s (id %d, owner %s)", a.Slug, a.ID, a.Owner.Login)
}

// GoString keeps %#v from printing the key.
func (a CreatedApp) GoString() string { return a.String() }

// Format keeps every verb, %+v included, from printing the key.
func (a CreatedApp) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, a.String()) }

// manifestCode is what GitHub's codes look like. The code arrives on a
// browser redirect and goes into a URL path, so anything else is refused.
var manifestCode = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ConvertManifest exchanges the code from the manifest redirect for the App:
// POST /app-manifests/{code}/conversions. It needs no token; the code, valid
// for an hour and once, is the credential.
func ConvertManifest(ctx context.Context, client *http.Client, apiBase, code string) (CreatedApp, error) {
	if !manifestCode.MatchString(code) {
		return CreatedApp{}, errors.New("github app: the redirect carried a malformed code")
	}
	base := strings.TrimSuffix(apiBase, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	path := "/app-manifests/" + code + "/conversions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, http.NoBody)
	if err != nil {
		return CreatedApp{}, fmt.Errorf("github app: build request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "kiln")

	resp, err := client.Do(req)
	if err != nil {
		return CreatedApp{}, fmt.Errorf("github app: convert the manifest: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return CreatedApp{}, fmt.Errorf("github app: read the conversion: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		// The body is not quoted: on success it holds the key, and nothing
		// here needs to know what an error body holds to report the status.
		return CreatedApp{}, fmt.Errorf("github app: GitHub answered %d to the manifest conversion "+
			"(codes are single-use and expire after an hour)", resp.StatusCode)
	}
	var app CreatedApp
	if err := json.Unmarshal(body, &app); err != nil {
		return CreatedApp{}, errors.New("github app: unreadable conversion response")
	}
	if app.ID == 0 || app.PEM == "" || app.HTMLURL == "" {
		return CreatedApp{}, errors.New("github app: the conversion response lacks the App's id, key or URL")
	}
	return app, nil
}

// kilnPermissions are the permissions kiln uses: what `kiln app create`
// grants and what every installation token asks for, so the two cannot drift.
func kilnPermissions() map[string]string {
	return map[string]string{
		"checks":        "write",
		"statuses":      "write",
		"contents":      "write",
		"pull_requests": "write",
		"metadata":      "read",
	}
}
