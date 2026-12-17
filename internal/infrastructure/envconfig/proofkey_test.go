package envconfig

import (
	"strings"
	"testing"
)

func TestProofKey(t *testing.T) {
	tests := []struct {
		value   string
		tree    bool
		wantErr bool
	}{
		{"", false, false},
		{"commit", false, false},
		{"tree", true, false},
		{" tree ", true, false},
		{"Tree", false, true},
		{"yes", false, true},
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
		})
	}
}

func TestAnInvalidProofKeyStopsBoot(t *testing.T) {
	t.Setenv(VarProofKey, "trees")
	if err := Load().Validate(); err == nil || !strings.Contains(err.Error(), VarProofKey) {
		t.Fatalf("Validate = %v, want a refusal naming %s", err, VarProofKey)
	}
}
