package cli

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// A run that compared a re-attested note shows both results: the gate
// decided, and what the note would have done, and why.
func TestARunShowsTheComparedReattestedNote(t *testing.T) {
	for name, tc := range map[string]struct {
		rec     *run.ReattestedNote
		skipped bool
		want    string
	}{
		"stood in": {&run.ReattestedNote{Note: strings.Repeat("a", 40), Accepted: true, Reason: "re-attested from abc"}, true,
			"reattest the remote's re-attested note aaaaaaa stood in for the gate (re-attested from abc)\n"},
		"none":     {nil, false, ""},
		"accepted": {&run.ReattestedNote{Note: strings.Repeat("a", 40), Accepted: true, Reason: "re-attested from abc"}, false, "reattest the remote's re-attested note aaaaaaa would have stood in (re-attested from abc); the gate decided\n"},
		"refused, another proof stood in": {&run.ReattestedNote{Note: strings.Repeat("a", 40), Reason: "the parent's prove check is not green"}, true,
			"reattest the remote's re-attested note aaaaaaa would not have stood in: the parent's prove check is not green; another proof stood in for the gate\n"},
		"refused": {&run.ReattestedNote{Note: strings.Repeat("a", 40), Reason: "the last full run of main failed: a full gate is required"}, false,
			"reattest the remote's re-attested note aaaaaaa would not have stood in: the last full run of main failed: a full gate is required; the gate decided\n"},
	} {
		t.Run(name, func(t *testing.T) {
			io, buf := captureIO()
			r := &run.Run{Reattested: tc.rec, Skipped: tc.skipped}
			if tc.rec != nil && tc.rec.Accepted && tc.skipped {
				r.ProofNote = tc.rec.Note // the note itself stood in
			}
			printReattested(io, r)
			if buf.String() != tc.want {
				t.Errorf("printed %q, want %q", buf.String(), tc.want)
			}
		})
	}
}

// kiln box install carries KILN_REATTESTED into the unit, like the box's
// other settings.
func TestBoxInstallCarriesReattested(t *testing.T) {
	t.Setenv("KILN_REATTESTED", "compare")
	if carriedEnv()["KILN_REATTESTED"] != "compare" {
		t.Errorf("carried %v, want KILN_REATTESTED=compare", carriedEnv())
	}
}
