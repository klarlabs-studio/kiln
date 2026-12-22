package gitcred

import "strings"

// HasCredential says whether a remote URL carries a credential: a password
// under any scheme, or any user name under one other than ssh. GitHub takes
// a token as an https user name (https://TOKEN@github.com/...), so a bare
// user name there is a credential too; an ssh user name (ssh://git@host,
// git@host:path) is not. kiln hands a remote's URL to git, and git to its
// helpers, as command-line arguments, which every user on the machine can
// read (#288 review): such a URL is refused, never redacted and used.
func HasCredential(raw string) bool {
	raw = strings.TrimSpace(raw)
	i := strings.Index(raw, "://")
	if i < 0 {
		// A path, or scp-like user@host:path, which is ssh.
		return false
	}
	scheme := strings.ToLower(raw[:i])
	authority := raw[i+3:]
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return false
	}
	switch scheme {
	case "ssh", "git+ssh", "ssh+git":
		return strings.Contains(authority[:at], ":")
	}
	return true
}
