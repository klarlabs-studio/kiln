package gitcli

import (
	"net/url"
	"strings"
)

// SourceURI renders a git remote URL as the source URI a provenance records:
// git+https://host/path, or git+ssh://host/path, with no credentials, query,
// fragment or ".git" suffix.
//
// It exists for remotes that are not GitHub. Without it a box on GitLab or a
// self-hosted server produced provenance naming no repository at all, and a
// release cannot be created from that (ADR 0002). The provenance is signed and
// published, so a token in the remote URL — the usual way an https remote
// carries one — must not survive: the user info is dropped whole, never
// trimmed.
//
// A local path or file:// URL yields "": it names a directory on the box, which
// nobody reading the provenance can resolve, and a fabricated URL is worse than
// none.
func SourceURI(remote string) string {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return ""
	}
	if !strings.Contains(remote, "://") {
		remote = scpToURL(remote)
		if remote == "" {
			return ""
		}
	}
	u, err := url.Parse(remote)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https", "http", "ssh":
	default:
		return ""
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	if path == "" {
		return ""
	}
	return "git+" + scheme + "://" + u.Host + "/" + path
}

// scpToURL turns git's scp-like form, [user@]host:path, into an ssh URL. A
// string with no colon before its first slash is a local path, not this form.
func scpToURL(remote string) string {
	colon := strings.Index(remote, ":")
	if colon <= 0 {
		return ""
	}
	if slash := strings.Index(remote, "/"); slash >= 0 && slash < colon {
		return ""
	}
	hostPart, path := remote[:colon], remote[colon+1:]
	if at := strings.LastIndex(hostPart, "@"); at >= 0 {
		hostPart = hostPart[at+1:]
	}
	if hostPart == "" || path == "" {
		return ""
	}
	return "ssh://" + hostPart + "/" + strings.TrimPrefix(path, "/")
}
