package envconfig

import (
	"strings"
	"testing"
)

func TestPipelineFrom(t *testing.T) {
	tests := []struct {
		value      string
		fromCommit bool
		wantErr    bool
	}{
		{"", false, false},
		{"operator", false, false},
		{"commit", true, false},
		{" commit ", true, false},
		{"Commit", false, true},
		{"yes", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv(VarPipelineFrom, tt.value)
			env := Load()
			err := env.validatePipelineFrom()
			if (err != nil) != tt.wantErr {
				t.Fatalf("validate %q: err = %v, wantErr %v", tt.value, err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), VarPipelineFrom) {
				t.Errorf("the refusal does not name the variable: %v", err)
			}
			if !tt.wantErr && env.PipelineFromCommit() != tt.fromCommit {
				t.Errorf("PipelineFromCommit() = %v, want %v", env.PipelineFromCommit(), tt.fromCommit)
			}
		})
	}
}
