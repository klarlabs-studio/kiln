package gitcred

import "testing"

// A remote URL carries a credential when anything but an ssh user name sits
// before its host: a password anywhere, and any user name over https or
// http, since GitHub accepts a token as the user name. Such a URL reaches
// git's argv, which every user on the machine can read.
func TestHasCredential(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://github.com/acme/app.git":                       false,
		"https://x-access-token:SECRET@github.com/acme/app.git": true,
		"https://SECRET@github.com/acme/app.git":                true,
		"http://user:pw@git.example.com/app.git":                true,
		"HTTPS://Token@GitHub.com/acme/app":                     true,
		"https://github.com/acme/app@v1.git":                    false,
		"https://github.com/acme/app.git?x=a@b":                 false,
		"ssh://git@github.com/acme/app.git":                     false,
		"ssh://git:SECRET@github.com/acme/app.git":              true,
		"git+ssh://git@github.com/acme/app.git":                 false,
		"git@github.com:acme/app.git":                           false,
		"/srv/git/app.git":                                      false,
		"file:///srv/git/app.git":                               false,
		"git://user@host/app.git":                               true,
		"  https://SECRET@github.com/acme/app.git  ":            true,
		"https://user%3Apw@github.com/acme/app.git":             true,
		"https://github.com:443/acme/app.git":                   false,
		"":                                                      false,
		"https://github.com?x=a@b":                              false,
		"https://github.com#a@b":                                false,
		"SSH://git@github.com/acme/app.git":                     false,
		"  ssh://git@github.com/acme/app.git":                   false,
	} {
		if got := HasCredential(raw); got != want {
			t.Errorf("HasCredential(%q) = %v, want %v", raw, got, want)
		}
	}
}
