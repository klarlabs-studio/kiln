package envconfig

import (
	"fmt"
	"strings"
)

// VarReattested decides what a box does with a re-attested note: a note
// warden carried over to a merge commit from the pull request's gate.
//
// A box setting, never a pipeline field, for KILN_PROOF_KEY's reason: a
// commit must not decide for itself that it needs no gate.
const VarReattested = "KILN_REATTESTED"

// ReattestedMode is what a box does with a re-attested note.
type ReattestedMode string

const (
	// ReattestedOff refuses a re-attested note on purpose; the gate runs
	// in full. The default.
	ReattestedOff ReattestedMode = "off"
	// ReattestedCompare runs the full gate, then judges the note and
	// records both results. It never changes the run's result.
	ReattestedCompare ReattestedMode = "compare"
	// ReattestedAccept lets a verified re-attested note stand in for the
	// gate of a trusted push to the watched branch, with the branch green;
	// any doubt is the full gate.
	ReattestedAccept ReattestedMode = "accept"
)

// ReattestedMode is this box's KILN_REATTESTED; off when unset.
func (e Env) ReattestedMode() ReattestedMode {
	switch m := ReattestedMode(e.Reattested); m {
	case ReattestedCompare, ReattestedAccept:
		return m
	}
	return ReattestedOff
}

func (e Env) validateReattested() error {
	switch ReattestedMode(e.Reattested) {
	case "", ReattestedOff, ReattestedCompare, ReattestedAccept:
		return nil
	}
	return fmt.Errorf("%s=%q: want %q (the default), %q or %q", VarReattested, e.Reattested,
		ReattestedOff, ReattestedCompare, ReattestedAccept)
}

func loadReattested(raw string) string { return strings.TrimSpace(raw) }
