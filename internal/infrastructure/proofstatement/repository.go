package proofstatement

import (
	"net"
	"net/url"
	"strings"
)

// RepositoryIdentity is the repository a remote URL names, as host and
// path: "host/path", or "host:port/path" for a port other than 22 or 443.
// The host is lower-cased; the path is kept exactly, but for one leading
// and one trailing slash and one trailing ".git". The scheme (https, http,
// git), a user and its password, and the ports 22 and 443 don't count, and
// git's scp form, git@host:path with a relative path, names the same.
// ok is false for any form it can't take apart: an ssh:// URL (its path is
// from the root, the scp form's from the login's home), a local path, a
// query or fragment, an escape, an empty or dotted path segment, an IP
// address. Such a URL is never a match.
func RepositoryIdentity(raw string) (identity string, ok bool) {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n\\%?#[]") || strings.IndexFunc(raw, isControl) >= 0 {
		return "", false
	}
	host, port, path, ok := splitRemote(raw)
	if !ok || !plainHost(host) {
		return "", false
	}
	switch port {
	case "", "22", "443":
	default:
		if strings.Trim(port, "0123456789") != "" {
			return "", false
		}
		host += ":" + port
	}
	path = strings.TrimPrefix(path, "/")
	path = strings.TrimSuffix(path, "/")
	path = strings.TrimSuffix(path, ".git")
	if path == "" {
		return "", false
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return strings.ToLower(host) + "/" + path, true
}

// splitRemote takes a URL or git's scp form apart into host, port and path.
func splitRemote(raw string) (host, port, path string, ok bool) {
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Opaque != "" || u.Host == "" || strings.HasSuffix(u.Host, ":") {
			return "", "", "", false
		}
		switch strings.ToLower(u.Scheme) {
		// An ssh URL's path is from the root, the scp form's from the
		// login's home: the same words name two places, so ssh URLs are
		// not taken apart.
		case "https", "http", "git":
		default:
			return "", "", "", false
		}
		if strings.HasPrefix(u.Path, "/~") {
			// A user's home: another place than the same path from the root.
			return "", "", "", false
		}
		return u.Hostname(), u.Port(), u.Path, true
	}
	host, path, found := strings.Cut(raw, ":")
	if !found {
		return "", "", "", false
	}
	// git's scp form: a path relative to the login's home. An absolute or
	// a home path names another place than the relative one, so it is not
	// taken apart.
	if strings.Contains(host, "/") || strings.HasPrefix(path, "/") || strings.HasPrefix(path, "~") {
		return "", "", "", false
	}
	// The path is from that login's home, so only the login forges use,
	// git, is taken apart: another login, or none, may name another place.
	login, host, found := strings.Cut(host, "@")
	if !found || login != "git" {
		return "", "", "", false
	}
	return host, "", path, true
}

// plainHost is a DNS name: letters, digits, dots, hyphens, underscores;
// never an IP address.
func plainHost(host string) bool {
	if host == "" || net.ParseIP(host) != nil {
		return false
	}
	for _, r := range host {
		ok := r == '.' || r == '-' || r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }
