package envconfig

import (
	"fmt"
	"strings"
)

// AllowsLFS reports whether KILN_GIT_FILTERS lets a checkout run git-lfs.
func (e Env) AllowsLFS() bool {
	for f := range strings.SplitSeq(e.GitFilters, ",") {
		if strings.TrimSpace(f) == "lfs" {
			return true
		}
	}
	return false
}

// validateGitFilters refuses a driver kiln cannot pin (#238). A checkout runs
// no filter driver the clone's configuration names; kiln writes the command
// of each one it allows, and it knows git-lfs's only.
func (e Env) validateGitFilters() error {
	for f := range strings.SplitSeq(e.GitFilters, ",") {
		if f = strings.TrimSpace(f); f != "" && f != "lfs" {
			return fmt.Errorf("KILN_GIT_FILTERS: %q is not a filter kiln can run: only lfs is supported, "+
				"with the git-lfs on PATH at boot", f)
		}
	}
	return nil
}
