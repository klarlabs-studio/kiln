package envconfig

import (
	"strings"
	"testing"
)

// ADR 0021 is counted dry before it skips anything: dry is the default,
// off turns the count off, and reuse itself is not built yet.
func TestSameTreeIsDryByDefaultAndCannotBeTurnedOn(t *testing.T) {
	for _, tc := range []struct {
		value   string
		dry     bool
		refused string
	}{
		{"", true, ""},
		{"dry", true, ""},
		{" dry ", true, ""},
		{"off", false, ""},
		{"on", false, "not built yet"},
		{"yes", false, "want"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			e := Env{SameTree: loadSameTree(tc.value)}
			err := e.validateSameTree()
			if tc.refused == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused) ||
				!strings.Contains(err.Error(), VarSameTree)) {
				t.Fatalf("err = %v, want a refusal naming %s and %q", err, VarSameTree, tc.refused)
			}
			if got := e.SameTreeDry(); got != tc.dry {
				t.Errorf("SameTreeDry = %v, want %v", got, tc.dry)
			}
		})
	}
}
