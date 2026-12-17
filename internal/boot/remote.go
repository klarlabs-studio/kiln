package boot

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/remoteref"
)

// pinRemote fixes, once at boot, the URL every trusted "which commit is that
// ref" question asks (#220). Later the clone's configuration is never read
// for it: a gate can write .git/config or .git/commondir while kilnd or
// kiln watch runs, and an ask that resolved the remote's name through the
// clone would then be redirected to the attacker.
//
// The URL is the watched remote's as the clone names it now, before this
// process starts any run, from configuration the git guard restores after
// every untrusted run (#141). A GitHub remote is pinned as the canonical
// https://github.com/<owner>/<repo>.git, so the box's token answers and no
// other host or protocol is involved. Without a remote URL, GITHUB_REPOSITORY
// names the repository. Otherwise nothing is pinned, and every ask fails.
func pinRemote(ctx context.Context, read, ask execx.Runner, dir, name, envRepo string) remoteref.Remote {
	if name == "" {
		name = "origin"
	}
	r := remoteref.Remote{Name: name, Runner: ask}
	res, err := read.Run(ctx, execx.Cmd{Name: "git", Args: []string{"remote", "get-url", "--", name}, Dir: dir})
	switch url := strings.TrimSpace(res.Stdout); {
	case err == nil && url != "":
		r.URL = canonical(url)
	case envRepo != "":
		repo, perr := github.ParseRepo(envRepo)
		if perr != nil {
			r.Err = fmt.Errorf("GITHUB_REPOSITORY %q: %w", envRepo, perr)
			break
		}
		r.URL = githubURL(repo)
	default:
		r.Err = errors.New("the clone has no URL for " + name + " and GITHUB_REPOSITORY is unset")
	}
	return r
}

// canonical is a github.com remote's https URL, over SSH or HTTPS alike, or
// any other URL as it is.
func canonical(url string) string {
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
