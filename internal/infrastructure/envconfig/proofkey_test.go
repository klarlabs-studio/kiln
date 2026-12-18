package envconfig

import (
	"strings"
	"testing"
)

func TestProofKey(t *testing.T) {
	tests := []struct {
		value            string
		tree, equivalent bool
		wantErr          bool
	}{
		{"", false, false, false},
		{"commit", false, false, false},
		{"tree", true, false, false},
		{" tree ", true, false, false},
		// The equivalent key (#208, ADR 0016), alone or with the tree key.
		{"equivalent", false, true, false},
		{"tree,equivalent", true, true, false},
		{"equivalent, tree", true, true, false},
		{"Tree", false, false, true},
		{"yes", false, false, true},
		{"tree,", false, false, true},
		{"tree,tree", false, false, true},
		{"commit,tree", false, false, true},
		{"tree,merge", false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv(VarProofKey, tt.value)
			env := Load()
			err := env.validateProofKey()
			if (err != nil) != tt.wantErr {
				t.Fatalf("validate %q: err = %v, wantErr %v", tt.value, err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), VarProofKey) {
				t.Errorf("the refusal does not name the variable: %v", err)
			}
			if !tt.wantErr && env.TreeProofs() != tt.tree {
				t.Errorf("TreeProofs() = %v, want %v", env.TreeProofs(), tt.tree)
			}
			if !tt.wantErr && env.EquivalentProofs() != tt.equivalent {
				t.Errorf("EquivalentProofs() = %v, want %v", env.EquivalentProofs(), tt.equivalent)
			}
		})
	}
}

func TestAnInvalidProofKeyStopsBoot(t *testing.T) {
	t.Setenv(VarProofKey, "trees")
	if err := Load().Validate(); err == nil || !strings.Contains(err.Error(), VarProofKey) {
		t.Fatalf("Validate = %v, want a refusal naming %s", err, VarProofKey)
	}
}
