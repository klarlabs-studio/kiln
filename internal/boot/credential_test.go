package boot

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/obs"
)

const secret = "ghp_SECRETSECRETSECRET"

// A remote URL that carries a credential stops boot, for the operator's
// settings and the clone's remote alike: kiln would hand it to git in argv,
// which every user on the machine can read. The refusal names the setting
// and never the URL (#288 review).
func TestARemoteURLWithACredentialIsRefused(t *testing.T) {
	clean := "https://github.com/acme/app.git"
	for name, c := range map[string]struct {
		env                envconfig.Env
		origin             string
		insteadOf, pushURL string
		names              string
	}{
		"KILN_REMOTE_URL, a token as the user": {env: envconfig.Env{RemoteURL: "https://" + secret + "@github.com/acme/app.git"},
			origin: clean, names: "KILN_REMOTE_URL"},
		"KILN_REMOTE_URL, user and password": {env: envconfig.Env{RemoteURL: "https://x-access-token:" + secret + "@github.com/acme/app.git"},
			origin: clean, names: "KILN_REMOTE_URL"},
		"KILN_REMOTE_URLS": {origin: clean, names: "KILN_REMOTE_URLS"},
		"the clone's origin": {env: envconfig.Env{RemoteURL: clean},
			origin: "https://x-access-token:" + secret + "@github.com/acme/app.git", names: "remote origin"},
		"the clone's push URL": {env: envconfig.Env{RemoteURL: clean}, origin: clean,
			pushURL: "https://" + secret + "@github.com/acme/app.git", names: "remote origin"},
		"an insteadOf rule": {env: envconfig.Env{RemoteURL: clean}, origin: clean,
			insteadOf: "https://" + secret + "@github.com/", names: "remote origin"},
		"an insteadOf rule for fetching only": {env: envconfig.Env{RemoteURL: clean}, origin: clean,
			pushURL: "ssh://git@github.com/acme/app.git", insteadOf: "https://" + secret + "@github.com/", names: "remote origin"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := gittest.New(t)
			repo.Commit("first", "a.txt", "a\n")
			repo.Git("remote", "add", "origin", c.origin)
			if c.pushURL != "" {
				repo.Git("remote", "set-url", "--push", "origin", c.pushURL)
			}
			if c.insteadOf != "" {
				repo.Git("config", "url."+c.insteadOf+".insteadOf", "https://github.com/")
			}
			env := c.env
			if c.names == "KILN_REMOTE_URLS" {
				env.RemoteURLs = map[string]string{envconfig.CanonicalDir(repo.Dir): "https://" + secret + "@github.com/acme/app.git"}
			}
			err := refuseRemoteCredentials(t.Context(), execx.NewSystem(), repo.Dir, "", env, false)
			if err == nil {
				t.Fatal("a URL carrying a credential was accepted")
			}
			if !strings.Contains(err.Error(), c.names) || !strings.Contains(err.Error(), "credential") {
				t.Errorf("the refusal does not name %s: %v", c.names, err)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "github.com/acme") {
				t.Errorf("the refusal prints the URL: %v", err)
			}
		})
	}
}

// ssh user names and clean https URLs boot as before.
func TestARemoteURLWithoutACredentialBoots(t *testing.T) {
	for _, origin := range []string{"https://github.com/acme/app.git", "git@github.com:acme/app.git", "ssh://git@github.com/acme/app.git"} {
		repo := gittest.New(t)
		repo.Commit("first", "a.txt", "a\n")
		repo.Git("remote", "add", "origin", origin)
		env := envconfig.Env{RemoteURL: "ssh://git@github.com/acme/app.git"}
		if err := refuseRemoteCredentials(t.Context(), execx.NewSystem(), repo.Dir, "", env, false); err != nil {
			t.Errorf("origin %s: %v", origin, err)
		}
	}
	// No clone, no remote: nothing to refuse.
	if err := refuseRemoteCredentials(t.Context(), execx.NewSystem(), t.TempDir(), "", envconfig.Env{}, false); err != nil {
		t.Errorf("no repository: %v", err)
	}
}

// Build itself refuses: what used to be accepted and stripped from
// provenance now stops boot, naming the setting.
func TestBuildRefusesACredentialInTheRemoteURL(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	e := env(t)
	e.RemoteURL = "https://oauth2:" + secret + "@gitlab.example.com/team/app.git"
	_, err := Build(t.Context(), Options{Dir: repo.Dir, Env: &e, Log: obs.Discard()})
	if err == nil || !strings.Contains(err.Error(), "KILN_REMOTE_URL carries a credential") || strings.Contains(err.Error(), secret) {
		t.Errorf("Build = %v, want the refusal naming KILN_REMOTE_URL and not the URL", err)
	}
}
