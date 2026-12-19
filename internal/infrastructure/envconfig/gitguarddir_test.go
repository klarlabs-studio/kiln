package envconfig

import "testing"

// A relative KILN_GITGUARD_DIR puts the records under whatever directory
// the process starts in: a box's clone, which its untrusted runs write, or
// another directory for each command, where no box sees another's (#266).
func TestKilnGitGuardDirMustBeAbsolute(t *testing.T) {
	for _, tc := range []struct {
		v  string
		ok bool
	}{{"", true}, {"/var/kiln/gitguard", true}, {"gitguard", false}, {"./gitguard", false}, {"../x", false}} {
		e := Env{GitGuardDir: tc.v}
		if err := e.Validate(); (err == nil) != tc.ok {
			t.Errorf("KILN_GITGUARD_DIR=%q: Validate = %v", tc.v, err)
		}
	}
}
