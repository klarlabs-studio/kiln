package boot

import (
	"context"
	"fmt"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/gitcred"
)

// credentialAdvice is what a refusal says to do instead: the box
// authenticates with its token or GitHub App, never with a URL.
const credentialAdvice = "set it without a user name or password (an https URL as " +
	"https://github.com/<owner>/<repo>.git, or ssh); the box authenticates with its token or GitHub App"

// refuseRemoteCredentials stops boot when a remote URL kiln would hand to
// git carries a credential (#288 review): the operator's settings
// (KILN_REMOTE_URLS for dir, KILN_REMOTE_URL) and the clone's remote name,
// as configured, as its push URL, and as git rewrites it (insteadOf). git
// takes the URL, and its https helper gets it again, as command-line
// arguments, which every user on the machine can read. The refusal names
// where the URL is set and never prints it.
//
// The pinned URL itself needs no insteadOf check: remoteref asks it with no
// system, global or clone configuration (askEnv: GIT_CONFIG_NOSYSTEM,
// GIT_CONFIG_GLOBAL=/dev/null, and no repository), so no rewrite rule can
// add a credential to it (#324 review).
func refuseRemoteCredentials(ctx context.Context, runner execx.Runner, dir, name string, env envconfig.Env, fleet bool) error {
	if name == "" {
		name = "origin"
	}
	if gitcred.HasCredential(env.RemoteURLs[envconfig.CanonicalDir(dir)]) {
		return fmt.Errorf("KILN_REMOTE_URLS: the entry for %s carries a credential in its URL: %s", dir, credentialAdvice)
	}
	if !fleet && gitcred.HasCredential(env.RemoteURL) {
		return fmt.Errorf("KILN_REMOTE_URL carries a credential in its URL: %s", credentialAdvice)
	}
	for _, args := range [][]string{
		{"config", "--get-all", "remote." + name + ".url"},
		{"config", "--get-all", "remote." + name + ".pushurl"},
		{"remote", "get-url", "--all", "--", name},
		{"remote", "get-url", "--push", "--all", "--", name},
	} {
		res, err := runner.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: dir})
		if err != nil {
			continue // no repository, no such remote or key
		}
		for _, line := range strings.Split(res.Stdout, "\n") {
			if gitcred.HasCredential(line) {
				return fmt.Errorf("the clone's remote %s carries a credential in its URL (git remote set-url %s): %s",
					name, name, credentialAdvice)
			}
		}
	}
	return nil
}
