package execx

import "testing"

// A fork's environment loses what can carry a credential even when its name
// does not say TOKEN or SECRET (audit M4):
//   - paths to credential files: the value is not the secret, the file is,
//     and a command that can read the path can read the file;
//   - connection strings: postgres://user:pass@host lives in *_URL, *_DSN,
//     *_URI; and PEM blobs in *_PEM.
func TestScrubCoversCredentialPathsAndConnectionStrings(t *testing.T) {
	scrubbed := []string{
		"KUBECONFIG", "NETRC", "GNUPGHOME", "NPM_CONFIG_USERCONFIG",
		"DOCKER_CERT_PATH", "DOCKER_TLS_CERTDIR",
		"AWS_SHARED_CREDENTIALS_FILE", "AWS_CONFIG_FILE", "SSL_KEY_FILE",
		"DATABASE_URL", "REDIS_URL", "SENTRY_DSN", "MONGO_URI", "app_url", "SIGNING_PEM",
	}
	for _, name := range scrubbed {
		if !IsSecretVar(name) {
			t.Errorf("%s reaches a fork", name)
		}
	}

	// What a build needs and cannot leak much with.
	kept := []string{
		"PATH", "HOME", "GOPATH", "GOPROXY", "GOFLAGS", "NODE_OPTIONS", "SSL_CERT_FILE",
		"LANG", "TERM", "CI", "URL_SAFE_MODE", "DSN_COUNT",
	}
	for _, name := range kept {
		if IsSecretVar(name) {
			t.Errorf("%s is scrubbed, but a build needs it and it carries no credential", name)
		}
	}

	got := Scrub([]string{"DATABASE_URL=postgres://db.internal/app", "PATH=/bin", "KUBECONFIG=/home/op/.kube/config"})
	if len(got) != 1 || got[0] != "PATH=/bin" {
		t.Errorf("Scrub = %v, want only PATH", got)
	}
}
