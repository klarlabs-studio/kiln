package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"

	"go.klarlabs.de/kiln/internal/boot"
)

// checkPinnedKeys says which of the box's pinned keys (KILN_TRUSTED_KEYS)
// is its own, the key warden signs this checkout's gate with, and which
// are others' (ADR 0017). Run as a box user after its move, that names a
// key pinned while a directory on its PATH could still be replaced, so the
// owner can check the keys again once those directories are closed. It
// names public fingerprints only, a full public key by its fingerprint, and
// warns, never fails: which keys a box trusts is the owner's choice.
func (r *doctorReport) checkPinnedKeys(ctx context.Context, deps *boot.Deps) {
	if len(deps.Env.TrustedKeys) == 0 {
		return
	}
	own, err := gateSigner(ctx, deps)
	if err != nil {
		r.note("cannot tell which pinned key is this box's own: warden named no key it signs with here")
		return
	}
	pinned := false
	for i, entry := range deps.Env.TrustedKeys {
		fp := pinnedFingerprint(entry)
		switch fp {
		case "":
			r.note("KILN_TRUSTED_KEYS entry %d is not a warden key or fingerprint kiln can read", i+1)
		case own:
			pinned = true
			r.ok("KILN_TRUSTED_KEYS %s: this box's own warden key, the one its gate signs with", fp)
		default:
			r.ok("KILN_TRUSTED_KEYS %s: another signer's key, not this box's own: a note it signed "+
				"stands in for this box's gate", fp)
		}
	}
	if !pinned {
		r.warn("this box's own warden key %s is not in KILN_TRUSTED_KEYS: the box re-proves "+
			"commits it proved itself", own)
	}
}

// pinnedFingerprint is the fingerprint a KILN_TRUSTED_KEYS entry names, in
// the form `warden key show` prints it: a warden fingerprint (16 hex
// digits) or an SSH one (SHA256:…) as it is, a base64 ed25519 public key as
// warden's fingerprint of it, the first 8 bytes of its SHA-256 in hex.
// "" for anything else.
func pinnedFingerprint(entry string) string {
	entry = strings.TrimSpace(entry)
	switch {
	case isWardenFingerprint(entry), isSSHFingerprint(entry):
		return entry
	}
	pub, err := base64.StdEncoding.DecodeString(entry)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return ""
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// isWardenFingerprint says whether s is warden's own fingerprint form:
// exactly 16 lowercase hex digits.
func isWardenFingerprint(s string) bool {
	if len(s) != 16 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}
