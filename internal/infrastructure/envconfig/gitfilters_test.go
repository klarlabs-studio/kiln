package envconfig

import "testing"

func TestKilnGitFiltersAllowsOnlyLFS(t *testing.T) {
	for _, tc := range []struct {
		v  string
		ok bool
	}{{"", true}, {"lfs", true}, {" lfs , ", true}, {"x", false}, {"lfs,x", false}} {
		e := Env{GitFilters: tc.v}
		if err := e.validateGitFilters(); (err == nil) != tc.ok {
			t.Errorf("KILN_GIT_FILTERS=%q: %v", tc.v, err)
		}
	}
	if (Env{}).AllowsLFS() || !(Env{GitFilters: "lfs"}).AllowsLFS() {
		t.Error("AllowsLFS")
	}
}
