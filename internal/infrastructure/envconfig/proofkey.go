package envconfig

import (
	"fmt"
	"strings"
)

// VarProofKey selects what a proof is keyed by (#191, warden ADR 0010):
// "commit" (the default, also when unset) accepts only a commit's own note;
// "tree" also lets a trusted proof of another commit with the same tree, the
// same resolved policy and the same runner identity stand in for the gate.
//
// It is a box setting and never a pipeline field. A pipeline can be read
// from the commit under test (ADR 0005), and a commit that could turn reuse
// on would decide for itself that it needs no gate.
const VarProofKey = "KILN_PROOF_KEY"

const (
	proofKeyCommit = "commit"
	proofKeyTree   = "tree"
)

// TreeProofs reports that this box opted in to tree-keyed proofs.
func (e Env) TreeProofs() bool { return e.ProofKey == proofKeyTree }

func (e Env) validateProofKey() error {
	switch e.ProofKey {
	case "", proofKeyCommit, proofKeyTree:
		return nil
	default:
		return fmt.Errorf("%s=%q: want %q (the default) or %q", VarProofKey, e.ProofKey,
			proofKeyCommit, proofKeyTree)
	}
}

func loadProofKey(raw string) string { return strings.TrimSpace(raw) }
