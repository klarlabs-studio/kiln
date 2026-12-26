package cli

import (
	"testing"

	"go.klarlabs.de/kiln/internal/domain/policy"
	"go.klarlabs.de/kiln/internal/infrastructure/verify"
)

// The policy's signature.provenanceOnly reaches the verifier (#388); a
// policy without it asks for the image signature as before.
func TestThePolicysProvenanceOnlyReachesTheVerifier(t *testing.T) {
	var on, off verify.Options
	applyPolicy(&on, policy.Policy{Signature: policy.Signature{ProvenanceOnly: true}})
	applyPolicy(&off, policy.Policy{})
	if !on.ProvenanceOnly || off.ProvenanceOnly {
		t.Errorf("ProvenanceOnly = %v with the line, %v without; want true, false", on.ProvenanceOnly, off.ProvenanceOnly)
	}
}
