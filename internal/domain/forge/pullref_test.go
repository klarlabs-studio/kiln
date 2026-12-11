package forge

import "testing"

func TestPullFromRef(t *testing.T) {
	tests := []struct {
		ref  string
		want int
	}{
		{"refs/pull/7/head", 7},
		{"refs/pull/123/head", 123},
		{"refs/pull/0/head", 0},
		{"refs/pull/-1/head", 0},
		{"refs/pull/7/merge", 0},
		{"refs/pull/x/head", 0},
		{"refs/heads/main", 0},
		{"", 0},
	}
	for _, tt := range tests {
		if got := PullFromRef(tt.ref); got != tt.want {
			t.Errorf("PullFromRef(%q) = %d, want %d", tt.ref, got, tt.want)
		}
	}
}
