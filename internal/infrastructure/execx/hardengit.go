package execx

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// hardenedGitConfig is git configuration every subprocess kiln starts gets,
// whatever the repository's own .git/config says.
//
// A fork's gate runs in a worktree whose git directory is the box clone's,
// and it can write there: a hook, or an fsmonitor command, would run in the
// next trusted run, with the operator's secrets (#141). Configuration passed
// through GIT_CONFIG_COUNT outranks the repository's, and reaches git run by
// warden and goreleaser as well as kiln's own.
//
// Replace refs are off for the same reason: a `git replace` written into the
// clone makes ls-tree, cat-file and worktree add answer with another object,
// so a commit's content would no longer be the commit's (review S-1).
//
// The commit-graph and the multi-pack-index are caches git trusts without
// checking them against the objects: a planted objects/info/commit-graph
// names another tree for a commit, and a planted multi-pack-index sends an
// id to another object (#241). Off, git reads the commits and each pack's
// own index.
var hardenedGitConfig = [][2]string{
	{"core.hooksPath", os.DevNull},
	{"core.fsmonitor", "false"},
	{"core.useReplaceRefs", "false"},
	{"core.commitGraph", "false"},
	{"core.multiPackIndex", "false"},
}

// hardenedGitEnv is git's own environment switches for the same (#228):
//
//   - GIT_NO_REPLACE_OBJECTS turns replace refs off for every git and every
//     tool that runs one, whatever its config handling, and with them any
//     namespace GIT_REPLACE_REF_BASE names;
//   - GIT_GRAFT_FILE points git at an empty graft file. .git/info/grafts
//     gives a commit other parents, and neither core.useReplaceRefs nor
//     GIT_NO_REPLACE_OBJECTS turns it off: a planted graft would change a
//     trusted run's history (its changelog, the base it diffs against,
//     whether a commit is on the watched ref).
//   - GIT_NO_LAZY_FETCH stops a git that misses an object from fetching it
//     from a promisor remote (#241). A run can make the clone a partial
//     clone whose remote runs a command of its choosing
//     (remote.<name>.uploadpack), and delete an object a trusted run
//     needs: that command would run with the trusted run's environment,
//     and its objects would be taken unhashed.
//
// A caller's own values for these, and GIT_REPLACE_REF_BASE, are dropped.
var hardenedGitEnv = [][2]string{
	{"GIT_NO_REPLACE_OBJECTS", "1"},
	{"GIT_GRAFT_FILE", os.DevNull},
	{"GIT_NO_LAZY_FETCH", "1"},
}

// droppedGitEnv are variables HardenGit removes from the caller's
// environment: hardenedGitEnv's own, and the replace-ref namespace.
var droppedGitEnv = []string{"GIT_NO_REPLACE_OBJECTS", "GIT_GRAFT_FILE", "GIT_NO_LAZY_FETCH", "GIT_REPLACE_REF_BASE"}

// HardenGit returns env with hardenedGitConfig appended to any
// GIT_CONFIG_COUNT entries it already carries, and hardenedGitEnv set.
func HardenGit(env []string) []string {
	count := 0
	out := make([]string, 0, len(env)+2*len(hardenedGitConfig)+len(hardenedGitEnv)+1)
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				count = n
			}
			continue
		}
		if name, _, _ := strings.Cut(kv, "="); slices.Contains(droppedGitEnv, name) {
			continue
		}
		out = append(out, kv)
	}
	for _, kv := range hardenedGitEnv {
		out = append(out, kv[0]+"="+kv[1])
	}
	for i, kv := range hardenedGitConfig {
		out = append(out,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", count+i, kv[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", count+i, kv[1]))
	}
	return append(out, fmt.Sprintf("GIT_CONFIG_COUNT=%d", count+len(hardenedGitConfig)))
}
