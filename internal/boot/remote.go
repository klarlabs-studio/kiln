package boot

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcli"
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
// PinRemote is the remote trusted decisions ask, pinned from env as boot
// pins it: doctor pins it again from a box's installed unit (#383).
func PinRemote(plain, token execx.Runner, dir, name string, env envconfig.Env, fleet bool) remoteref.Remote {
	return pinRemote(plain, token, dir, name, env, fleet)
}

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

// operatorRepository names the box's GitHub repository from the operator's
// settings only (#236), as pinRemote names its URL: the pinned URL when it
// is on github.com, and GITHUB_REPOSITORY outside a fleet. The repository
// decides whether a pull request is a fork, which webhook deliveries are
// admitted, where Checks and proposals go and what provenance names as the
// source; the clone's own remote URL, which the untrusted runs can rewrite,
// is never read for it.
//
// Two settings naming different repositories name none: kiln cannot tell
// which the operator meant, and with none checks are off and every pull
// request is a fork. A pinned URL on another forge names no GitHub
// repository, but its source URI (gitcli.SourceURI, credentials stripped)
// still names the source in provenance.
func operatorRepository(pin remoteref.Remote, env envconfig.Env, fleet bool) (github.Repo, string, error) {
	if pin.Err != nil {
		return github.Repo{}, "", fmt.Errorf("no repository: %w", pin.Err)
	}
	fromURL, onGitHub := githubRepoOf(pin.URL)
	var fromEnv github.Repo
	if !fleet && env.Repository != "" {
		repo, err := github.ParseRepo(env.Repository)
		if err != nil {
			return github.Repo{}, "", fmt.Errorf("GITHUB_REPOSITORY %q: %w", env.Repository, err)
		}
		fromEnv = repo
	}
	switch {
	case onGitHub && fromEnv.Valid() && !strings.EqualFold(fromURL.String(), fromEnv.String()):
		return github.Repo{}, "", fmt.Errorf("%s names %s but GITHUB_REPOSITORY names %s: set one, or both to the same repository",
			pin.From, fromURL, fromEnv)
	case onGitHub:
		return fromURL, "", nil
	case fromEnv.Valid():
		return fromEnv, "", nil
	}
	return github.Repo{}, gitcli.SourceURI(pin.URL),
		fmt.Errorf("the pinned URL %s (%s) is not a github.com repository", gitcred.RedactURL(pin.URL), pin.From)
}

// githubRepoOf is owner/name of a pinned github.com URL. CanonicalRemoteURL
// writes one as https://github.com/<owner>/<name>.git, unless it carries
// credentials, which stay where the operator put them.
func githubRepoOf(raw string) (github.Repo, bool) {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || !strings.EqualFold(u.Hostname(), "github.com") || u.Port() != "" {
		return github.Repo{}, false
	}
	repo, err := github.ParseRepo(strings.TrimPrefix(u.Path, "/"))
	return repo, err == nil
}

// OperatorRepository is the GitHub repository the operator's settings in env
// name for the box in dir, as Build derives it (#236): for a box found by
// its unit, whose clone's own origin its untrusted runs can rewrite.
func OperatorRepository(dir string, env envconfig.Env) (github.Repo, error) {
	repo, _, err := operatorRepository(pinRemote(nil, nil, dir, "", env, false), env, false)
	return repo, err
}
