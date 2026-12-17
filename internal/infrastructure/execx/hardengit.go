package execx

import (
	"fmt"
	"os"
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
var hardenedGitConfig = [][2]string{
	{"core.hooksPath", os.DevNull},
	{"core.fsmonitor", "false"},
	{"core.useReplaceRefs", "false"},
}

// HardenGit returns env with hardenedGitConfig appended to any
// GIT_CONFIG_COUNT entries it already carries.
func HardenGit(env []string) []string {
	count := 0
	out := make([]string, 0, len(env)+2*len(hardenedGitConfig)+1)
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				count = n
			}
			continue
		}
		out = append(out, kv)
	}
	for i, kv := range hardenedGitConfig {
		out = append(out,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", count+i, kv[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", count+i, kv[1]))
	}
	return append(out, fmt.Sprintf("GIT_CONFIG_COUNT=%d", count+len(hardenedGitConfig)))
}
