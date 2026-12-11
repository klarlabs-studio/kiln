package verify

import (
	"fmt"
	"path"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/attest"
)

// checkOrigin holds the artifact to the repository and refs the policy
// allows (#145). Both are read from the signed provenance, kiln's own
// externalParameters or GitHub's workflow block, never from flags. It
// returns false when the policy sets no constraint.
func checkOrigin(stmt attest.Statement, opts Options) (Link, bool) {
	if opts.SourceRepository == "" && len(opts.SourceRefs) == 0 {
		return Link{}, false
	}
	params := stmt.Predicate.BuildDefinition.ExternalParameters
	repo, ref := params.Repository, params.Ref
	if w := params.Workflow; w != nil {
		if repo == "" {
			repo = w.Repository
		}
		if ref == "" {
			ref = w.Ref
		}
	}

	if opts.SourceRepository != "" && normaliseRepo(repo) != normaliseRepo(opts.SourceRepository) {
		return Link{"source origin", Fail, fmt.Sprintf(
			"built from %s; the policy requires %s", orNone(repo), opts.SourceRepository)}, true
	}
	if len(opts.SourceRefs) > 0 {
		if ref == "" {
			return Link{"source origin", Fail, "the provenance names no ref; the policy requires " +
				strings.Join(opts.SourceRefs, " or ")}, true
		}
		matched := false
		for _, pattern := range opts.SourceRefs {
			if ok, _ := path.Match(pattern, ref); ok {
				matched = true
				break
			}
		}
		if !matched {
			return Link{"source origin", Fail, fmt.Sprintf(
				"built from %s; the policy allows %s", ref, strings.Join(opts.SourceRefs, " or "))}, true
		}
	}
	return Link{"source origin", Pass, fmt.Sprintf("built from %s at %s", orNone(repo), orNone(ref))}, true
}

// normaliseRepo makes git+https://github.com/Org/App.git and
// github.com/org/app the same repository.
func normaliseRepo(repo string) string {
	r := strings.ToLower(strings.TrimSpace(repo))
	r = strings.TrimPrefix(r, "git+")
	if _, rest, ok := strings.Cut(r, "://"); ok {
		r = rest
	}
	r = strings.TrimSuffix(strings.TrimSuffix(r, "/"), ".git")
	return r
}
