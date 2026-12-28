package envconfig

import (
	"strings"
	"testing"
)

// KILN_REATTESTED decides what a box does with a re-attested note: off
// (the default) refuses it on purpose, compare judges it after the full
// gate and records both, accept lets a verified one stand in. Any other
// value stops the box from starting.
func TestReattestedIsOffByDefault(t *testing.T) {
	for _, tc := range []struct {
		value   string
		mode    ReattestedMode
		refused string
	}{
		{"", ReattestedOff, ""},
		{"off", ReattestedOff, ""},
		{" compare ", ReattestedCompare, ""},
		{"accept", ReattestedAccept, ""},
		{"on", ReattestedOff, "want"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			e := Env{Reattested: loadReattested(tc.value)}
			err := e.validateReattested()
			if tc.refused == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused) ||
				!strings.Contains(err.Error(), VarReattested)) {
				t.Fatalf("err = %v, want a refusal naming %s and %q", err, VarReattested, tc.refused)
			}
			if tc.refused == "" {
				if got := e.ReattestedMode(); got != tc.mode {
					t.Errorf("ReattestedMode = %q, want %q", got, tc.mode)
				}
			}
		})
	}
}

// The setting is the box's: Load reads it from the box's environment, and
// a value it refuses stops Load.
func TestAnUnknownReattestedValueStopsTheBox(t *testing.T) {
	e := LoadFrom(func(k string) string {
		if k == VarReattested {
			return "sometimes"
		}
		return ""
	})
	if err := e.Validate(); err == nil || !strings.Contains(err.Error(), VarReattested) {
		t.Errorf("Validate: %v, want the setting refused", err)
	}
}
