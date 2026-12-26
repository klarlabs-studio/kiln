package envconfig

import (
	"fmt"
	"strings"
)

// VarSameTree is ADR 0021's setting: whether a box counts, without skipping
// anything, the trusted pushes whose same-tree parent's proof would have
// stood in for the gate. "dry" (the default, also when unset) counts; "off"
// doesn't. Reuse itself is not built yet, so no value turns it on.
//
// A box setting, never a pipeline field, for KILN_PROOF_KEY's reason: a
// commit must not decide for itself that it needs no gate.
const VarSameTree = "KILN_SAME_TREE"

const (
	sameTreeDry = "dry"
	sameTreeOff = "off"
)

// SameTreeDry reports that this box counts ADR 0021's reuse dry.
func (e Env) SameTreeDry() bool { return e.SameTree == "" || e.SameTree == sameTreeDry }

func (e Env) validateSameTree() error {
	switch e.SameTree {
	case "", sameTreeDry, sameTreeOff:
		return nil
	case "on":
		return fmt.Errorf("%s=on: the reuse is not built yet (ADR 0021); want %q (the default) or %q",
			VarSameTree, sameTreeDry, sameTreeOff)
	}
	return fmt.Errorf("%s=%q: want %q (the default) or %q", VarSameTree, e.SameTree, sameTreeDry, sameTreeOff)
}

func loadSameTree(raw string) string { return strings.TrimSpace(raw) }
