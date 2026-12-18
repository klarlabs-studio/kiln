package envconfig

import (
	"fmt"
	"slices"
	"strings"
)

// VarProofKey selects what a proof may be keyed by. "commit" (the default,
// also when unset) accepts only a commit's own note. Otherwise it is a
// comma-separated list of keys that may lend another commit's proof:
//
//   - "tree" (#191, warden ADR 0010): a trusted proof of a commit with the
//     same tree, the same resolved policy and the same runner identity;
//   - "equivalent" (#208, kiln ADR 0016, warden ADR 0012): a trusted proof
//     of the merge result the operator's warden gated with --merge-result,
//     for the commit a forge's update-branch made from the same head and
//     base. It needs a warden with merge-result proofs (warden#448).
//
// It is a box setting and never a pipeline field. A pipeline can be read
// from the commit under test (ADR 0005), and a commit that could turn reuse
// on would decide for itself that it needs no gate.
const VarProofKey = "KILN_PROOF_KEY"

const (
	proofKeyCommit     = "commit"
	proofKeyTree       = "tree"
	proofKeyEquivalent = "equivalent"
)

// TreeProofs reports that this box opted in to tree-keyed proofs.
func (e Env) TreeProofs() bool { return e.proofKeys()[proofKeyTree] }

// EquivalentProofs reports that this box opted in to merge-result proofs.
func (e Env) EquivalentProofs() bool { return e.proofKeys()[proofKeyEquivalent] }

// proofKeys is the set of lending keys KILN_PROOF_KEY names, empty for the
// commit key or a value validation refuses.
func (e Env) proofKeys() map[string]bool {
	keys, err := parseProofKeys(e.ProofKey)
	if err != nil {
		return nil
	}
	return keys
}

func parseProofKeys(raw string) (map[string]bool, error) {
	if raw == "" || raw == proofKeyCommit {
		return map[string]bool{}, nil
	}
	keys := map[string]bool{}
	for part := range strings.SplitSeq(raw, ",") {
		k := strings.TrimSpace(part)
		switch {
		case !slices.Contains([]string{proofKeyTree, proofKeyEquivalent}, k):
			return nil, fmt.Errorf("unknown key %q", k)
		case keys[k]:
			return nil, fmt.Errorf("%q named twice", k)
		}
		keys[k] = true
	}
	return keys, nil
}

func (e Env) validateProofKey() error {
	if _, err := parseProofKeys(e.ProofKey); err != nil {
		return fmt.Errorf("%s=%q: %w; want %q (the default), or a list of %q and %q", VarProofKey, e.ProofKey, err,
			proofKeyCommit, proofKeyTree, proofKeyEquivalent)
	}
	return nil
}

func loadProofKey(raw string) string { return strings.TrimSpace(raw) }
