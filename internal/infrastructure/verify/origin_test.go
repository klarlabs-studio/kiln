package verify

import (
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/attest"
)

func statementFrom(repo, ref string) attest.Statement {
	var s attest.Statement
	s.Predicate.BuildDefinition.ExternalParameters.Repository = repo
	s.Predicate.BuildDefinition.ExternalParameters.Ref = ref
	return s
}

// The origin is read from the signed provenance, never from flags (#145).
func TestCheckOrigin(t *testing.T) {
	kiln := statementFrom("git+https://github.com/org/app", "refs/heads/feature")
	tag := statementFrom("git+https://github.com/org/app", "refs/tags/v1.2.0")
	main := statementFrom("https://github.com/Org/App.git", "refs/heads/main")
	var actions attest.Statement
	actions.Predicate.BuildDefinition.ExternalParameters.Workflow = &attest.WorkflowParameters{
		Repository: "https://github.com/org/app", Ref: "refs/heads/main",
	}

	tests := []struct {
		name string
		stmt attest.Statement
		opts Options
		want Status
	}{
		{"an unlisted ref is refused", kiln, Options{SourceRefs: []string{"refs/heads/main"}}, Fail},
		{"a tag matching the glob", tag, Options{SourceRefs: []string{"refs/heads/main", "refs/tags/v*"}}, Pass},
		{"the listed branch", main, Options{SourceRefs: []string{"refs/heads/main"}}, Pass},
		{"the repository, normalised", main, Options{SourceRepository: "github.com/org/app"}, Pass},
		{"another repository", kiln, Options{SourceRepository: "github.com/org/other"}, Fail},
		{"GitHub Actions provenance", actions, Options{SourceRepository: "github.com/org/app", SourceRefs: []string{"refs/heads/main"}}, Pass},
		{"provenance that names no ref", statementFrom("git+https://github.com/org/app", ""), Options{SourceRefs: []string{"refs/heads/main"}}, Fail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			link, ok := checkOrigin(tt.stmt, tt.opts)
			if !ok {
				t.Fatal("no origin link for a constrained policy")
			}
			if link.Status != tt.want {
				t.Errorf("status %v (%s), want %v", link.Status, link.Detail, tt.want)
			}
		})
	}

	if _, ok := checkOrigin(kiln, Options{}); ok {
		t.Error("an unconstrained policy produced an origin link")
	}
}
