package gitcli

import (
	"strings"
	"testing"
)

func TestSourceURINamesARemoteAnyoneCanResolve(t *testing.T) {
	cases := []struct {
		name, remote, want string
	}{
		{"https", "https://gitlab.example.com/team/app.git", "git+https://gitlab.example.com/team/app"},
		{"https without .git", "https://codeberg.org/team/app", "git+https://codeberg.org/team/app"},
		{"trailing slash", "https://gitlab.example.com/team/app/", "git+https://gitlab.example.com/team/app"},
		{"port kept", "https://git.internal:8443/team/app.git", "git+https://git.internal:8443/team/app"},
		{"nested groups", "https://gitlab.com/org/sub/group/app.git", "git+https://gitlab.com/org/sub/group/app"},
		{"scp-like ssh", "git@gitlab.example.com:team/app.git", "git+ssh://gitlab.example.com/team/app"},
		{"ssh url", "ssh://git@git.internal:2222/team/app.git", "git+ssh://git.internal:2222/team/app"},
		{"http", "http://git.lan/team/app.git", "git+http://git.lan/team/app"},
		{"surrounding space", "  https://gitlab.example.com/team/app.git\n", "git+https://gitlab.example.com/team/app"},
		// A local path or file:// URL names a directory on the box, which no
		// one reading the provenance can resolve. Empty, not a fabrication.
		{"local path", "/srv/git/app.git", ""},
		{"relative path", "../app.git", ""},
		{"file url", "file:///srv/git/app.git", ""},
		{"empty", "", ""},
		{"host only", "https://gitlab.example.com/", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := SourceURI(c.remote); got != c.want {
				t.Errorf("SourceURI(%q) = %q, want %q", c.remote, got, c.want)
			}
		})
	}
}

// The provenance is signed and published. A credential in the remote URL
// must never reach it, in any position git accepts one.
func TestSourceURINeverCarriesACredential(t *testing.T) {
	for _, remote := range []string{
		"https://oauth2:SECRETVALUE@gitlab.example.com/team/app.git",
		"https://SECRETVALUE@gitlab.example.com/team/app.git",
		"https://x-access-token:SECRETVALUE@gitlab.example.com/team/app.git?private_token=SECRETVALUE",
		"https://gitlab.example.com/team/app.git#SECRETVALUE",
		"ssh://deploy:SECRETVALUE@git.internal/team/app.git",
	} {
		got := SourceURI(remote)
		if got == "" {
			t.Errorf("SourceURI(%q) is empty; the repository is identifiable", remote)
		}
		for _, leak := range []string{"SECRETVALUE", "@", "?", "#"} {
			if strings.Contains(got, leak) {
				t.Errorf("SourceURI(%q) = %q, carries %q", remote, got, leak)
			}
		}
	}
}
