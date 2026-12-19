package envconfig

import (
	"fmt"
	"path/filepath"
)

// ValidateGitGuardDir refuses a relative KILN_GITGUARD_DIR (#266). It would
// put the git guard's records under whatever directory the process starts
// in: a box's clone, which its untrusted runs can write, or a different
// directory for each command, where no box sees another box's records.
func ValidateGitGuardDir(v string) error {
	if v != "" && !filepath.IsAbs(v) {
		return fmt.Errorf("KILN_GITGUARD_DIR=%q is not an absolute path: give the directory in full, "+
			"or leave it unset for <user cache dir>/kiln/gitguard", v)
	}
	return nil
}
