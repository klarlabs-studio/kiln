package proofstatement

import "testing"

func TestARepositorysIdentityIsItsHostAndPath(t *testing.T) {
	same := "github.com/o/r"
	for in, want := range map[string]string{
		"https://github.com/o/r.git":            same,
		"https://github.com/o/r":                same,
		"https://github.com/o/r/":               same,
		"https://github.com/o/r.git/":           same,
		"git@github.com:o/r.git":                same,
		"https://x:token@GitHub.COM:443/o/r":    same,
		"git://github.com/o/r.git":              same,
		"https://github.com/O/R":                "github.com/O/R",
		"https://github.com:8443/o/r":           "github.com:8443/o/r",
		"https://github.com/o/r.git.git":        "github.com/o/r.git",
		"https://git.example/group/sub/project": "git.example/group/sub/project",
	} {
		got, ok := RepositoryIdentity(in)
		if !ok || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{
		"", "o/r", "github.com", "/srv/git/r.git", "file:///srv/git/r.git", `C:\git\r`,
		"https://github.com/", "https:///o/r", "https://github.com/o/r?x=1", "https://github.com/o/r#top",
		"https://github.com/o/../r", "https://github.com/o//r", "https://github.com/o/./r",
		"https://github.com:abc/o/r", "https://gith ub.com/o/r", "https://github.com/o%2Fr",
		"https://[::1]/o/r", "git@github.com:", "@github.com:o/r", "https://github.com/o/r\n",
		// An absolute or home path in git's scp form names another place
		// than the relative one: not taken apart, never a match.
		"https://127.0.0.1/project.git", "git@10.0.0.1:project.git",
		"git@host:/project.git", "git@host:~/project.git", "git@host:~git/project.git", "ssh://host/~git/project.git",
		// An ssh URL's path is from the root, git's scp form's from the
		// login's home: never taken apart, so never a match.
		"ssh://git@github.com:22/o/r.git", "ssh://git@github.com/o/r.git", "git+ssh://github.com/o/r",
		"ssh+git://github.com/o/r",
		// In git's scp form the path is from the login's home: only the
		// login git, which forges use, is taken apart.
		"alice@host:project.git", "host:o/r.git",
	} {
		if got, ok := RepositoryIdentity(in); ok {
			t.Errorf("%q taken apart as %q, want refused", in, got)
		}
	}
}
