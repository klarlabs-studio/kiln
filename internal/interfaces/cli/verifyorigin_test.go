package cli

import (
	"slices"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/policy"
	"go.klarlabs.de/kiln/internal/infrastructure/verify"
)

// A policy's origin constraint reaches the verifier (#145).
func TestApplyPolicyCarriesTheOrigin(t *testing.T) {
	var p policy.Policy
	p.Source.Repository = "github.com/org/app"
	p.Source.Refs = []string{"refs/heads/main"}

	var opts verify.Options
	applyPolicy(&opts, p)
	if opts.SourceRepository != "github.com/org/app" || !slices.Equal(opts.SourceRefs, []string{"refs/heads/main"}) {
		t.Errorf("options = %+v", opts)
	}
}
