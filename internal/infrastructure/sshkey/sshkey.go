// Package sshkey checks the SSH key a box names for warden to sign source
// summaries with (KILN_WARDEN_SSH_KEY), the way warden itself will use it.
//
// Warden does not fail when that key cannot be used: it falls back to its own
// key, silently (review of #246, N1). A summary signed with the wrong key
// looks healthy to kiln and is rejected by every consumer that pins the SSH
// key, so kiln checks the key where it is configured, in doctor, and again
// against the signature warden made.
package sshkey

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Fingerprint returns the SHA256 fingerprint warden names the key at path
// by, as the keyid of a signature it makes with it, or why warden could not
// sign with it. path may name the private key or its .pub, as warden accepts
// both; the private key must be a readable file and its .pub, beside it, a
// public key.
func Fingerprint(path string) (string, error) {
	priv := strings.TrimSuffix(path, ".pub")
	if !filepath.IsAbs(priv) {
		return "", fmt.Errorf("the SSH signing key %q is not an absolute path", path)
	}
	if err := readable(priv); err != nil {
		return "", fmt.Errorf("the SSH signing key %s: %w", priv, err)
	}
	raw, err := os.ReadFile(priv + ".pub") //nolint:gosec // the operator's own configured key
	if err != nil {
		return "", fmt.Errorf("the SSH signing key %s has no public key beside it: %w", priv, err)
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(raw)
	if err != nil {
		return "", fmt.Errorf("the SSH signing key %s: %s.pub is not a public key: %w", priv, priv, err)
	}
	return ssh.FingerprintSHA256(key), nil
}

// readable reports whether path is a regular file this process can read.
func readable(path string) error {
	f, err := os.Open(path) //nolint:gosec // the operator's own configured key
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("is not a file")
	}
	if _, err := f.Read(make([]byte, 1)); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
