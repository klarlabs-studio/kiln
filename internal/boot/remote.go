package boot

import (
	"errors"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// errNoOperatorURL is why nothing is pinned when the operator named no URL.
var errNoOperatorURL = errors.New("the operator named no URL for it: set KILN_REMOTE_URL " +
	"(kiln box install records it in the unit) or GITHUB_REPOSITORY, or for kiln watch --repos " +
	"an entry in KILN_REMOTE_URLS")

// pinRemote fixes the URL every trusted "which commit is that ref" question
// asks (#220), from the operator's own settings and nothing else:
//
//  1. this directory's KILN_REMOTE_URLS entry;
//  2. KILN_REMOTE_URL, except in a fleet (kiln watch --repos), where one URL
//     cannot be every repository's;
//  3. GITHUB_REPOSITORY, likewise not in a fleet.
//
// The clone is never read for it: its .git/config, .git/commondir and the
// includes and insteadOf rules they bring are the untrusted runs' to write,
// and a process a gate left behind can rewrite them after the git guard
// finished. A GitHub URL is pinned as https://github.com/<owner>/<repo>.git,
// asked with the box's token (token); any other URL with the plain runner,
// so the token never reaches another host. With no setting nothing is
// pinned, and every ask fails.
func pinRemote(plain, token execx.Runner, dir, name string, env envconfig.Env, fleet bool) remoteref.Remote {
	if name == "" {
		name = "origin"
	}
	r := remoteref.Remote{Name: name}
	url, from := env.RemoteURLs[envconfig.CanonicalDir(dir)], "KILN_REMOTE_URLS"
	switch {
	case url != "":
	case fleet:
	case env.RemoteURL != "":
		url, from = env.RemoteURL, "KILN_REMOTE_URL"
	case env.Repository != "":
		repo, err := github.ParseRepo(env.Repository)
		if err != nil {
			r.Err = fmt.Errorf("GITHUB_REPOSITORY %q: %w", env.Repository, err)
			return r
		}
		url, from = githubURL(repo), "GITHUB_REPOSITORY"
	}
	if url == "" {
		r.Err = errNoOperatorURL
		return r
	}
	r.URL, r.From = CanonicalRemoteURL(url), from
	r.Runner = plain
	if strings.HasPrefix(r.URL, "https://") {
		r.Runner = token
	}
	return r
}

// CanonicalRemoteURL is a github.com remote's https URL, over SSH or HTTPS
// alike, or any other URL as it is.
func CanonicalRemoteURL(url string) string {
	url = strings.TrimSpace(url)
	if https, ok := gitcred.GitHubHTTPS(url); ok {
		return https
	}
	lower := strings.ToLower(url)
	for _, prefix := range []string{"https://github.com/", "http://github.com/"} {
		if strings.HasPrefix(lower, prefix) {
			if repo, err := github.ParseRepo(url[len(prefix):]); err == nil {
				return githubURL(repo)
			}
		}
	}
	return url
}

func githubURL(repo github.Repo) string {
	return "https://github.com/" + repo.Owner + "/" + repo.Name + ".git"
}
